// Join session-local temporary tables through a CTE to a permanent lookup table,
// demonstrating RunInSession, DefineTemporary, CreateTemporaryTable, and LIFO cleanup.
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type productsTable struct {
	schema.Table[productsTable, schema.CapMergeTree]
	ProductID   schema.Col[uint64]
	ProductName schema.Col[string]
}

type stagingTable struct {
	schema.Table[stagingTable, schema.CapPlain]
	ProductID schema.Col[uint64]
	Units     schema.Col[uint32]
}

type adjustmentsTable struct {
	schema.Table[adjustmentsTable, schema.CapPlain]
	ProductID schema.Col[uint64]
	Delta     schema.Col[uint32]
}

var (
	products = schema.Define("ckom_example_session_products", func(t *productsTable, d *schema.Def[schema.CapMergeTree]) {
		d.Engine(schema.MergeTree())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.ProductName = d.Col("product_name", schema.String())
		d.OrderBy(t.ProductID)
	})
	staging = schema.DefineTemporary("ckom_example_session_staging", func(t *stagingTable, d *schema.Def[schema.CapPlain]) {
		d.Engine(schema.Memory())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.Units = d.Col("units", schema.UInt32())
	})
	adjustments = schema.DefineTemporary("ckom_example_session_adjustments", func(t *adjustmentsTable, d *schema.Def[schema.CapPlain]) {
		d.Engine(schema.Memory())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.Delta = d.Col("delta", schema.UInt32())
	})
)

type joinedRow struct {
	Product string `db:"product_name" json:"product"`
	Units   uint32 `db:"units" json:"units"`
}

func expectedJoin() []joinedRow { return []joinedRow{{"pencil", 4}, {"eraser", 1}} }

func temporaryExists(ctx context.Context, exec ckexec.Executor, tableName string) (uint8, error) {
	plan, err := cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tableName)).ToSQL()
	if err != nil {
		return 0, err
	}
	return ckexec.ScalarPlan[uint8](ctx, exec, plan)
}

func run(ctx context.Context, client *ckhttp.Client) error {
	return runSession(ctx, client, client, ckexec.CreateSessionID())
}

func runSession(ctx context.Context, client ckexec.Executor, independent ckexec.Executor, sessionID string) (err error) {
	ddl, err := products.CreateDDL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, client, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", products).ToSQL()
		if dropErr == nil {
			_, dropErr = ckexec.Run(cleanup, client, dropPlan)
		}
		err = errors.Join(err, dropErr)
	}()

	seedProducts, err := query.InsertInto(products).
		Row(products.ProductID.Set(10), products.ProductName.Set("pencil")).
		Row(products.ProductID.Set(20), products.ProductName.Set("eraser")).
		ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, client, seedProducts, ckexec.WithSettings(query.Setting("async_insert", 0))); err != nil {
		return err
	}

	var closed *ckexec.Session
	var cleanupErr error
	got, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, session *ckexec.Session) ([]joinedRow, error) {
		closed = session
		if err := session.CreateTemporaryTable(ctx, staging); err != nil {
			return nil, err
		}
		if err := session.CreateTemporaryTable(ctx, adjustments); err != nil {
			return nil, err
		}
		seedStaging, err := query.InsertInto(staging).
			Row(staging.ProductID.Set(10), staging.Units.Set(3)).
			Row(staging.ProductID.Set(20), staging.Units.Set(1)).
			Row(staging.ProductID.Set(99), staging.Units.Set(5)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, seedStaging, ckexec.WithSettings(query.Setting("async_insert", 0))); err != nil {
			return nil, err
		}
		seedAdjustments, err := query.InsertInto(adjustments).
			Row(adjustments.ProductID.Set(10), adjustments.Delta.Set(1)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, seedAdjustments, ckexec.WithSettings(query.Setting("async_insert", 0))); err != nil {
			return nil, err
		}

		exists, err := temporaryExists(ctx, independent, staging.TableName())
		if err != nil {
			return nil, fmt.Errorf("check independent staging visibility: %w", err)
		}
		if exists != 0 {
			return nil, errors.New("independent client can see the staging table")
		}

		s := staging.As("s")
		a := adjustments.As("a")
		p := products.As("p")
		staged := query.CTE("staged_orders",
			query.From(s).
				LeftJoin(a, s.ProductID.EqExpr(a.ProductID)).
				Select(
					s.ProductID.As("product_id"),
					expr.Call("plus", schema.UInt64(), s.Units, expr.IfNull(a.Delta, uint32(0))).Cast(schema.UInt32()).As("units"),
				),
		)
		stagedProduct := staged.ColByName("product_id", schema.UInt64())
		stagedUnits := staged.ColByName("units", schema.UInt32())
		q := query.FromCTE(staged).
			InnerJoin(p, stagedProduct.EqExpr(p.ProductID)).
			Select(p.ProductName, stagedUnits).
			OrderBy(stagedProduct.Asc())
		res, err := ckexec.ScanStructs[joinedRow](ctx, session, q)
		return res.Rows, err
	},
		ckexec.WithSessionID(sessionID),
		ckexec.WithSessionCleanupTimeout(5*time.Second),
		ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }),
	)
	if err = errors.Join(err, cleanupErr); err != nil {
		return err
	}
	if want := expectedJoin(); !slices.Equal(got, want) {
		return fmt.Errorf("joined rows = %v, want %v", got, want)
	}
	if _, err := closed.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"}); err == nil {
		return errors.New("closed session accepted a query")
	} else if detail, ok := ckexec.AsClickHouseError(err); !ok || detail.Kind != ckexec.ErrorKindSession ||
		detail.ExecutionState != ckexec.ExecutionStateNotSent {
		return fmt.Errorf("closed session query: %w", err)
	}
	// Check the original server-side session so a missing session ID cannot mask a failed DROP.
	exists, err := ckexec.RunInSession(ctx, independent, func(ctx context.Context, probe *ckexec.Session) (uint8, error) {
		return temporaryExists(ctx, probe, staging.TableName())
	}, ckexec.WithSessionID(sessionID), ckexec.WithSessionCheck(true))
	if err != nil {
		return fmt.Errorf("check staging cleanup: %w", err)
	}
	if exists != 0 {
		return errors.New("staging table still exists after session cleanup")
	}
	return nil
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print deterministic SQL capture without a server")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Fatal(err)
	}
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(payload)
	}
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	})
	if err != nil {
		return err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return err
	}
	return printJSON(map[string]any{"joined": expectedJoin(), "session_closed": true})
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

type recordedHTTPRequest struct {
	stmt         captureStatement
	sessionID    string
	sessionCheck bool
}

func printJSON(value any) error {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

const captureSessionID = "ckom_example_capture"

func capture(ctx context.Context) (capturePayload, error) {
	payload := capturePayload{
		Name:      "session-temp-table",
		Title:     "Temporary tables, CTEs, and LIFO cleanup in a pinned HTTP session",
		Transport: "http",
	}
	requests, err := recordSession(ctx)
	if err != nil {
		return payload, err
	}
	labels := []string{
		"create lookup",
		"insert products",
		"create temporary staging",
		"create temporary adjustments",
		"insert staging rows",
		"insert adjustment rows",
		"check independent visibility",
		"join CTE and lookup",
		"drop temporary adjustments (LIFO)",
		"drop temporary staging (LIFO)",
		"check staging cleanup",
		"drop lookup",
	}
	if len(requests) != len(labels) {
		return payload, fmt.Errorf("captured %d requests, want %d", len(requests), len(labels))
	}
	for i, req := range requests {
		stmt := req.stmt
		stmt.Label = labels[i]
		payload.Statements = append(payload.Statements, stmt)
	}
	return payload, nil
}

func recordSession(ctx context.Context) ([]recordedHTTPRequest, error) {
	var (
		mu       sync.Mutex
		tables   = map[string]string{}
		recorded []recordedHTTPRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()
		sql := queryParams.Get("query")
		params := map[string]string{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if sql == "" {
				sql = r.PostForm.Get("query")
			}
			for key, values := range r.PostForm {
				if name, ok := strings.CutPrefix(key, "param_"); ok && len(values) > 0 {
					params[name] = values[0]
				}
			}
		} else if sql == "" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
		format := ""
		if trimmed, ok := strings.CutSuffix(sql, "\nFORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		} else if trimmed, ok := strings.CutSuffix(sql, " FORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		}
		settings := map[string]string{}
		for key, values := range queryParams {
			if len(values) == 0 {
				continue
			}
			if name, ok := strings.CutPrefix(key, "param_"); ok {
				params[name] = values[0]
				continue
			}
			switch key {
			case "query", "query_id", "session_id", "session_check", "session_timeout", "database", "default_format":
			default:
				settings[key] = values[0]
			}
		}
		sessionID := queryParams.Get("session_id")
		sessionCheck := queryParams.Get("session_check") == "1"

		mu.Lock()
		defer mu.Unlock()
		var response string
		switch {
		case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "):
			for _, name := range []string{staging.TableName(), adjustments.TableName()} {
				if strings.Contains(sql, "`"+name+"`") {
					tables[name] = sessionID
				}
			}
		case strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
			for _, name := range []string{staging.TableName(), adjustments.TableName()} {
				if strings.Contains(sql, "`"+name+"`") {
					if owner, ok := tables[name]; ok && owner != sessionID {
						http.Error(w, "temporary table dropped in a different session", http.StatusInternalServerError)
						return
					}
					delete(tables, name)
				}
			}
		case strings.HasPrefix(sql, "EXISTS TEMPORARY TABLE "):
			format = cmp.Or(format, "JSON")
			var exists uint8
			if owner, ok := tables[staging.TableName()]; ok && owner != "" && owner == sessionID {
				exists = 1
			}
			response = fmt.Sprintf(`{"meta":[{"name":"result","type":"UInt8"}],"data":[{"result":%d}],"rows":1}`, exists)
			w.Header().Set("Content-Type", "application/json")
		case strings.Contains(sql, "INNER JOIN"):
			format = cmp.Or(format, "JSON")
			if sessionID == "" || tables[staging.TableName()] != sessionID || tables[adjustments.TableName()] != sessionID {
				http.Error(w, "join is outside the staging session", http.StatusInternalServerError)
				return
			}
			response = `{"meta":[{"name":"product_name","type":"String"},{"name":"units","type":"UInt32"}],"data":[{"product_name":"pencil","units":4},{"product_name":"eraser","units":1}],"rows":2}`
			w.Header().Set("Content-Type", "application/json")
		}
		recorded = append(recorded, recordedHTTPRequest{
			stmt: captureStatement{
				SQL:      sql,
				Params:   params,
				Settings: settings,
				Format:   format,
			},
			sessionID:    sessionID,
			sessionCheck: sessionCheck,
		})
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:     []string{server.URL},
		DisableProxy:  true,
		DefaultFormat: "JSON",
	})
	if err != nil {
		return nil, err
	}
	err = errors.Join(runSession(ctx, client, client, captureSessionID), client.Close())
	return recorded, err
}
