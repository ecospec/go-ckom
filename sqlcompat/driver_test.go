package sqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	ckom "github.com/MunMunMiao/go-ckom"
)

func TestConnectorOwnership(t *testing.T) {
	ctx := t.Context()
	if _, err := NewConnector(nil); !errors.Is(err, ErrNilClient) {
		t.Fatal(err)
	}
	m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		if req.Mode != "endpoint" {
			t.Fatal(req.Mode)
		}
		return ckom.TransportResponse{}, nil
	}}
	client := mockClient(t, m)
	if _, err := OpenDB(client, WithClientOptions()); err == nil {
		t.Fatal("client options accepted for a borrowed client")
	}
	if _, err := NewConnector(client, WithSettings(ckom.Settings{"invalid key": 1})); err == nil {
		t.Fatal("invalid settings accepted")
	}
	borrowed := must[driver.Connector](t)(NewConnector(client, nil))
	if _, ok := borrowed.Driver().(driver.DriverContext); !ok {
		t.Fatal("connector has no context-aware driver")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := borrowed.Connect(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	borrowedDB := sql.OpenDB(borrowed)
	check(t, borrowedDB.PingContext(ctx))
	check(t, borrowedDB.Close())
	check(t, borrowed.(io.Closer).Close())
	if _, err := borrowed.Connect(ctx); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if m.closes.Load() != 0 {
		t.Fatal("borrowed client was closed")
	}
	check(t, client.Ping(ctx))

	owned := must[driver.Connector](t)(NewConnector(client, WithCloseClient(true)))
	conn := must[driver.Conn](t)(owned.Connect(ctx))
	check(t, owned.(io.Closer).Close())
	if m.closes.Load() != 0 {
		t.Fatal("active logical connection lost its client")
	}
	check(t, conn.(driver.Pinger).Ping(ctx))
	check(t, conn.Close())
	check(t, conn.Close())
	check(t, owned.(io.Closer).Close())
	if m.closes.Load() != 1 {
		t.Fatalf("closed %d times", m.closes.Load())
	}
}

func TestDSNEntryPoints(t *testing.T) {
	const dsn = "http://alice:credential%21@localhost/default"
	for _, name := range []string{"connector", "legacy Driver.Open", "sql.Open", "opt out"} {
		t.Run(name, func(t *testing.T) {
			m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				if req.Auth.Username != "alice" || req.Auth.Password != "credential!" {
					t.Fatal("DSN auth failed")
				}
				return ckom.TransportResponse{}, nil
			}}
			opts := []Option{WithClientOptions(ckom.WithTransport(m))}
			switch name {
			case "connector":
				c := must[driver.Connector](t)(OpenConnectorDSN(dsn, opts...))
				db := sql.OpenDB(c)
				check(t, db.PingContext(t.Context()))
				check(t, db.Close())
			case "legacy Driver.Open":
				d := Driver{Options: opts}
				c := must[driver.Conn](t)(d.Open(dsn))
				check(t, c.(driver.Pinger).Ping(t.Context()))
				check(t, c.Close())
			case "sql.Open":
				const name = "sqlcompat-opt-in-test"
				if !slices.Contains(sql.Drivers(), name) {
					sql.Register(name, Driver{Options: opts})
				} else {
					// sql.Register has process-lifetime registrations.
					t.Skip("driver was already registered in this process")
				}
				db := must[*sql.DB](t)(sql.Open(name, dsn))
				check(t, db.PingContext(t.Context()))
				check(t, db.Close())
			case "opt out":
				c := must[driver.Connector](t)(OpenConnectorDSN(dsn, append(opts, WithCloseClient(false))...))
				check(t, c.(io.Closer).Close())
				if m.closes.Load() != 0 {
					t.Fatal("ownership override ignored")
				}
				check(t, c.(*connector).client.Close())
			}
			if got := m.closes.Load(); got != 1 {
				t.Fatalf("closed %d times", got)
			}
		})
	}
}

func TestDSNErrorsAreRedacted(t *testing.T) {
	for _, dsn := range []string{
		"http://secrets-user:secrets-password@bad host/default",
		"http://secrets-user:secrets%password@localhost/default",
		"http://secrets-user:secrets-password@localhost/default?unknown=secrets-option&unknown=twice",
	} {
		c, err := OpenConnectorDSN(dsn)
		if c != nil || err == nil || strings.Contains(fmt.Sprintf("%+v", err), "secrets") || errors.Unwrap(err) != nil {
			t.Fatalf("unsafe DSN error: %+v", err)
		}
	}
	invalid := Driver{Options: []Option{WithClientOptions(ckom.WithProtocol("invalid"))}}
	if _, err := invalid.Open("http://secrets-user:secrets-password@localhost"); err == nil || strings.Contains(err.Error(), "secrets") {
		t.Fatal(err)
	}
	if _, err := (Driver{Options: []Option{WithSettings(ckom.Settings{"bad key": 1})}}).OpenConnector("http://localhost"); err == nil {
		t.Fatal("accepted invalid settings")
	}
}

func TestConnectionAndStatementInterfaces(t *testing.T) {
	m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		switch req.SQL {
		case "SELECT {cksql_p1:String}":
			return ckom.TransportResponse{
				Columns: []ckom.ColumnMeta{{Name: "v", Type: ckom.String().TypeInfo()}},
				Rows:    [][]any{{req.Params["cksql_p1"]}},
			}, nil
		case "INSERT INTO t VALUES ({cksql_p1:String})":
			if req.Params["cksql_p1"] != "text" {
				t.Fatal(req.Params)
			}
			return ckom.TransportResponse{Statistics: ckom.QueryStatistics{Rows: 1}}, nil
		default:
			return ckom.TransportResponse{}, fmt.Errorf("unexpected query %q", req.SQL)
		}
	}}
	connector := must[driver.Connector](t)(NewConnector(mockClient(t, m)))
	c := must[driver.Conn](t)(connector.Connect(t.Context())).(*conn)
	defer c.Close()
	if _, err := c.Begin(); !errors.Is(err, ErrTransactionsUnsupported) {
		t.Fatal(err)
	}
	if _, err := c.BeginTx(t.Context(), driver.TxOptions{ReadOnly: true}); !errors.Is(err, ErrTransactionsUnsupported) {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	if _, err := db.BeginTx(t.Context(), nil); !errors.Is(err, ErrTransactionsUnsupported) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	check(t, c.ResetSession(t.Context()))
	if err := c.ResetSession(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.Ping(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.PrepareContext(canceled, "SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	query := must[driver.Stmt](t)(c.Prepare("SELECT ?"))
	if query.NumInput() != -1 {
		t.Fatal(query.NumInput())
	}
	r := must[driver.Rows](t)(query.Query([]driver.Value{"text"}))
	if err := r.Next(nil); err == nil {
		t.Fatal("wrong destination length accepted")
	}
	dest := make([]driver.Value, 1)
	check(t, r.Next(dest))
	if dest[0] != "text" || r.Next(dest) != io.EOF {
		t.Fatal(dest)
	}
	check(t, r.Close())
	check(t, query.Close())
	if _, err := query.Query(nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	command := must[driver.Stmt](t)(c.Prepare("INSERT INTO t VALUES (?)"))
	if affected := must[int64](t)(must[driver.Result](t)(command.Exec([]driver.Value{"text"})).RowsAffected()); affected != 1 {
		t.Fatal(affected)
	}
	check(t, command.Close())
	if _, err := command.Exec(nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	check(t, c.Close())
	if c.IsValid() || !errors.Is(c.ResetSession(t.Context()), driver.ErrBadConn) {
		t.Fatal("closed connection was reusable")
	}
	if _, err := c.Prepare("SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(t.Context(), "SELECT 1", nil); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if _, err := c.QueryContext(t.Context(), "SELECT 1", nil); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
}

func TestNilContext(t *testing.T) {
	connector := must[driver.Connector](t)(NewConnector(mockClient(t, &mockTransport{})))
	var ctx context.Context
	if c, err := connector.Connect(ctx); c != nil || !errors.Is(err, errNilContext) {
		t.Fatalf("Connect(nil) = %v, %v", c, err)
	}
	c := must[driver.Conn](t)(connector.Connect(t.Context())).(*conn)
	defer c.Close()
	if err := c.ResetSession(ctx); !errors.Is(err, errNilContext) {
		t.Fatalf("ResetSession(nil) = %v", err)
	}
	if err := c.Ping(ctx); !errors.Is(err, errNilContext) {
		t.Fatalf("Ping(nil) = %v", err)
	}
	if _, err := c.PrepareContext(ctx, "SELECT 1"); !errors.Is(err, errNilContext) {
		t.Fatalf("PrepareContext(nil) = %v", err)
	}
}

func TestErrorClassification(t *testing.T) {
	sour := errors.New("transport failure")
	for _, tc := range []struct {
		name                        string
		kind                        ckom.ErrorKind
		state                       ckom.ExecutionState
		cause                       error
		cancel, badConn, staysValid bool
	}{
		{"unsent", ckom.ErrorKindRequestFailed, ckom.ExecutionStateNotSent, sour, false, true, false},
		{"caller canceled", ckom.ErrorKindAborted, ckom.ExecutionStateNotSent, sour, true, false, false},
		{"permanent validation", ckom.ErrorKindClientValidation, ckom.ExecutionStateNotSent, sour, false, false, true},
		{"server rejection", ckom.ErrorKindRequestFailed, ckom.ExecutionStateRejected, sour, false, false, true},
		{"rejected decode", ckom.ErrorKindDecode, ckom.ExecutionStateRejected, sour, false, false, false},
		{"unknown with bad conn cause", ckom.ErrorKindRequestFailed, ckom.ExecutionStateUnknown, errors.Join(driver.ErrBadConn, sour), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				if tc.cancel {
					cancel()
				}
				return ckom.TransportResponse{}, &ckom.Error{Kind: tc.kind, ExecutionState: tc.state, Cause: tc.cause}
			}}
			c := must[driver.Conn](t)(must[driver.Connector](t)(NewConnector(mockClient(t, m))).Connect(ctx)).(*conn)
			defer c.Close()
			err := c.Ping(ctx)
			e, ok := ckom.AsClickHouseError(err)
			if !ok || e.Kind != tc.kind || e.ExecutionState != tc.state || !errors.Is(err, sour) ||
				errors.Is(err, driver.ErrBadConn) != tc.badConn || c.IsValid() != tc.staysValid {
				t.Fatalf("error %v, valid %v", err, c.IsValid())
			}
		})
	}
}

func TestRowsAffected(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		stats        uint64
		want         int64
		errText      string
	}{
		{"string count", `{"written_rows":"13"}`, 42, 13, ""},
		{"numeric zero", `{"written_rows":0}`, 42, 0, ""},
		{"empty summary", `{}`, 42, 42, ""},
		{"statistics", "", 42, 42, ""},
		{"unavailable", "", 0, 0, "unsupported operation"},
		{"maximum", `{"written_rows":"9223372036854775807"}`, 0, math.MaxInt64, ""},
		{"summary overflow", `{"written_rows":"9223372036854775808"}`, 42, 0, "overflow"},
		{"statistics overflow", "", math.MaxUint64, 0, "overflow"},
		{"bad JSON", `{`, 42, 0, "invalid ClickHouse summary"},
		{"negative", `{"written_rows":-1}`, 42, 0, "invalid written_rows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := execResult{ckom.ExecResult{Headers: http.Header{"X-ClickHouse-Summary": {tc.header}}, Statistics: ckom.QueryStatistics{Rows: tc.stats}}}
			n, err := result.RowsAffected()
			if n != tc.want || (tc.errText == "" && err != nil) || (tc.errText != "" && (err == nil || !strings.Contains(err.Error(), tc.errText))) {
				t.Fatalf("got (%d, %v)", n, err)
			}
			if tc.name == "unavailable" && !errors.Is(err, errors.ErrUnsupported) {
				t.Fatal(err)
			}
		})
	}
}

func TestConcurrentUseAndClose(t *testing.T) {
	m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		return ckom.TransportResponse{
			Columns: []ckom.ColumnMeta{{Name: "n", Type: ckom.Int64().TypeInfo()}},
			Rows:    [][]any{{req.Params["n"]}},
		}, nil
	}}
	c := must[driver.Connector](t)(NewConnector(mockClient(t, m), WithCloseClient(true)))
	db := sql.OpenDB(c)
	stmt := must[*sql.Stmt](t)(db.PrepareContext(t.Context(), "SELECT @n"))
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			var n int64
			err := stmt.QueryRowContext(t.Context(), sql.Named("n", int64(i))).Scan(&n)
			if err != nil || n != int64(i) {
				t.Errorf("row %d: got %d, %v", i, n, err)
			}
		})
	}
	wg.Wait()
	check(t, stmt.Close())
	active := must[*sql.Rows](t)(db.QueryContext(t.Context(), "SELECT @n", sql.Named("n", int64(42))))
	for range 8 {
		wg.Go(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if m.closes.Load() != 0 || !active.Next() {
		t.Fatal("active query interrupted by DB.Close")
	}
	check(t, active.Close())
	if m.closes.Load() != 1 {
		t.Fatal("client was not closed after the active query finished")
	}
}

func TestDependencyBoundary(t *testing.T) {
	list := func(args ...string) []string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", append([]string{"list"}, args...)...)
		cmd.Dir = ".."
		out := must[[]byte](t)(cmd.CombinedOutput())
		return strings.Fields(strings.Trim(string(out), "[]\n"))
	}
	stdlib := make(map[string]bool)
	for _, pkg := range list("std") {
		stdlib[pkg] = true
	}
	for _, item := range list("-f", "{{.Imports}} {{.TestImports}} {{.XTestImports}}", "./sqlcompat") {
		pkg := strings.Trim(item, "[]")
		if pkg == "" || pkg == "github.com/MunMunMiao/go-ckom" || pkg == "github.com/MunMunMiao/go-ckom/cktype" {
			continue
		}
		if !stdlib[pkg] || slices.Contains(strings.Split(pkg, "/"), "internal") {
			t.Errorf("disallowed import %q", pkg)
		}
	}
}
