// Join session-local staging rows to a permanent lookup table.
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

var (
	productKey  = ckom.Column("product_id", ckom.UInt64())
	productName = ckom.Column("product_name", ckom.String())
	products    = ckom.NewTable("ckom_example_session_products", ckom.NewMergeTree(), ckom.TableOptions{
		Columns: []ckom.AnyColumn{productKey, productName},
		OrderBy: []ckom.AnyExpr{productKey},
	})
	stageKey   = ckom.Column("product_id", ckom.UInt64())
	stageUnits = ckom.Column("units", ckom.UInt32())
	staging    = ckom.NewTable("ckom_example_session_staging", ckom.NewMemory(), ckom.TableOptions{
		Columns: []ckom.AnyColumn{stageKey, stageUnits}, Temporary: true,
	})
)

type joinedRow struct {
	Product string `db:"product_name" json:"product"`
	Units   uint32 `db:"units" json:"units"`
}

func expectedJoin() []joinedRow { return []joinedRow{{"pencil", 3}, {"eraser", 1}} }

func temporaryExists(ctx context.Context, runner ckom.Runner, opts ...ckom.ExecOption) (exists uint8, err error) {
	rows, err := runner.RawQueryFragment(ctx, cksql.Format("EXISTS TEMPORARY TABLE ?", cksql.Identifier(staging.Name())), opts...)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if !rows.Next() {
		return 0, cmp.Or(rows.Err(), ckom.ErrNoRows)
	}
	if err := rows.ScanRow(&exists); err != nil {
		return 0, err
	}
	if rows.Next() {
		return 0, ckom.ErrMultipleRows
	}
	return exists, rows.Err()
}

func run(ctx context.Context, client *ckom.Client) error {
	return runSession(ctx, client, client, ckom.CreateSessionID())
}

func runSession(ctx context.Context, client *ckom.Client, independent ckom.Runner, sessionID string) (err error) {
	if err := client.CreateTable(ctx, products); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = errors.Join(err, client.DropTable(cleanup, products, ckom.DropOptions{Sync: true}))
	}()
	if err := ckom.Insert(products).
		Values(ckom.Value(productKey, 10), ckom.Value(productName, "pencil")).
		Values(ckom.Value(productKey, 20), ckom.Value(productName, "eraser")).
		Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
		return err
	}

	var closed *ckom.Session
	got, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]joinedRow, error) {
		closed = session
		if err := session.CreateTemporaryTable(ctx, staging); err != nil {
			return nil, err
		}
		if err := ckom.Insert(staging).
			Values(ckom.Value(stageKey, 10), ckom.Value(stageUnits, 3)).
			Values(ckom.Value(stageKey, 20), ckom.Value(stageUnits, 1)).
			Values(ckom.Value(stageKey, 99), ckom.Value(stageUnits, 5)).
			Exec(ctx, session, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			return nil, err
		}
		exists, err := temporaryExists(ctx, independent)
		if err != nil {
			return nil, fmt.Errorf("check independent staging visibility: %w", err)
		}
		if exists != 0 {
			return nil, errors.New("independent client can see the staging table")
		}

		p := products.As("p")
		s := staging.As("s")
		dimensionKey := ckom.ColFrom(p, productKey)
		stagingKey := ckom.ColFrom(s, stageKey)
		return ckom.From(s).InnerJoin(p, ckom.EqExpr(stagingKey, dimensionKey)).OrderBy(ckom.Asc(stagingKey)).
			ScanStructs[joinedRow](ckom.ColFrom(p, productName), ckom.ColFrom(s, stageUnits)).All(ctx, session)
	}, ckom.WithSessionName(sessionID), ckom.WithSessionCleanupTimeout(5*time.Second))
	if err != nil {
		return err
	}
	if want := expectedJoin(); !slices.Equal(got, want) {
		return fmt.Errorf("joined rows = %v, want %v", got, want)
	}
	if err := closed.Exec(ctx, "SELECT 1"); err == nil {
		return errors.New("closed session accepted a query")
	} else if detail, ok := ckom.AsClickHouseError(err); !ok || detail.Kind != ckom.ErrorKindSession ||
		detail.ExecutionState != ckom.ExecutionStateNotSent {
		return fmt.Errorf("closed session query: %w", err)
	}
	// Check the original server-side session so a missing session ID cannot mask a failed DROP.
	exists, err := temporaryExists(ctx, independent, ckom.WithExecSessionID(sessionID), ckom.WithExecSessionCheck(true))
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if *captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if err := printJSON(payload); err != nil {
			log.Fatal(err)
		}
		return
	}
	client, err := ckom.Open(ckom.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckom.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		log.Fatal(err)
	}
	if err := printJSON(map[string]any{"joined": expectedJoin(), "session_closed": true}); err != nil {
		log.Fatal(err)
	}
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings ckom.Settings  `json:"settings"`
	Format   string         `json:"format"`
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
	payload := capturePayload{Name: "session-temp-table", Title: "Temporary tables in a pinned HTTP session", Transport: "http"}
	recording, err := recordSession(ctx)
	if err != nil {
		return payload, err
	}
	labels := []string{"create lookup", "insert products", "create temporary staging", "insert staging rows", "check independent visibility",
		"join lookup and staging", "drop temporary staging", "check staging cleanup", "drop lookup"}
	requests := recording.Requests()
	if len(requests) != len(labels) {
		return payload, fmt.Errorf("captured %d requests, want %d", len(requests), len(labels))
	}
	for i, req := range requests {
		payload.Statements = append(payload.Statements, captureStatement{labels[i], req.SQL, req.Params, req.Settings, req.Format})
	}
	return payload, nil
}

func recordSession(ctx context.Context) (*ckom.RecordingTransport, error) {
	recording := ckom.NewRecordingTransport(&sessionFixture{})
	client, err := ckom.Open(ckom.Config{Transport: recording})
	if err != nil {
		return nil, err
	}
	return recording, errors.Join(runSession(ctx, client, client, captureSessionID), client.Close())
}

type sessionFixture struct{ stagingSession string }

func (f *sessionFixture) Execute(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	var response ckom.TransportResponse
	switch {
	case strings.HasPrefix(req.SQL, "CREATE TEMPORARY TABLE"):
		f.stagingSession = req.SessionID
	case strings.HasPrefix(req.SQL, "DROP TEMPORARY TABLE"):
		if req.SessionID != f.stagingSession {
			return response, errors.New("temporary table dropped in a different session")
		}
		f.stagingSession = ""
	case strings.HasPrefix(req.SQL, "EXISTS TEMPORARY TABLE"):
		var exists uint8
		if f.stagingSession != "" && f.stagingSession == req.SessionID {
			exists = 1
		}
		response.Rows = [][]any{{exists}}
	case strings.Contains(req.SQL, "INNER JOIN"):
		if req.SessionID == "" || req.SessionID != f.stagingSession {
			return response, errors.New("join is outside the staging session")
		}
		for _, row := range expectedJoin() {
			response.Rows = append(response.Rows, []any{row.Product, row.Units})
		}
	}
	return response, nil
}
