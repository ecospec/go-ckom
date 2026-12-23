package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	exampleName  = "support-tickets"
	exampleTitle = "Support ticket queue with typed validation"
)

type ticketsTable struct {
	schema.Table[ticketsTable, schema.CapPlain]
	TicketID       schema.Col[uint32]
	Status         schema.Col[string]
	Priority       schema.Col[string]
	RequesterEmail schema.Col[string]
	Account        schema.Col[cktype.JSONDoc]
}

var (
	tickets = schema.DefineTemporary("tickets", func(t *ticketsTable, d *schema.Def[schema.CapPlain]) {
		d.Engine(schema.Memory())
		t.TicketID = d.Col("ticket_id", schema.UInt32())
		t.Status = d.Col("status", schema.Enum8(
			schema.EnumMember{Name: "new", Value: 1}, schema.EnumMember{Name: "open", Value: 2},
			schema.EnumMember{Name: "pending", Value: 3}, schema.EnumMember{Name: "hold", Value: 4},
			schema.EnumMember{Name: "solved", Value: 5}, schema.EnumMember{Name: "closed", Value: 6},
		))
		t.Priority = d.Col("priority", schema.Enum8(
			schema.EnumMember{Name: "low", Value: 1}, schema.EnumMember{Name: "normal", Value: 2},
			schema.EnumMember{Name: "high", Value: 3}, schema.EnumMember{Name: "urgent", Value: 4},
		))
		t.RequesterEmail = d.Col("requester_email", schema.String())
		t.Account = d.Col("account", schema.JSON("plan String"))
	})
	errInvalidEmail = errors.New("expected an email address")
)

type ticketInput struct {
	ID                                   uint32
	Status, Priority, Email, AccountJSON string
}

type queueRow struct {
	ID       uint32 `db:"ticket_id" json:"ticket_id"`
	Status   string `db:"status" json:"status"`
	Priority string `db:"priority" json:"priority"`
	Email    string `db:"requester_email" json:"requester_email"`
	Plan     string `db:"plan" json:"plan"`
}

func insertTickets(ctx context.Context, exec ckexec.Executor, rows ...ticketInput) error {
	ins := query.InsertInto(tickets)
	for _, row := range rows {
		email := strings.ToLower(strings.TrimSpace(row.Email))
		address, err := mail.ParseAddress(email)
		if err != nil || address.Address != email {
			return fmt.Errorf("ticket %d: %w", row.ID, errInvalidEmail)
		}
		doc, err := cktype.ParseJSONDoc([]byte(row.AccountJSON))
		if err != nil {
			return fmt.Errorf("ticket %d account: %w", row.ID, err)
		}
		ins = ins.Row(
			tickets.TicketID.Set(row.ID),
			tickets.Status.Set(row.Status),
			tickets.Priority.Set(row.Priority),
			tickets.RequesterEmail.Set(email),
			tickets.Account.Set(doc),
		)
	}
	plan, err := ins.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, exec, plan)
	return err
}

func queryTickets(ctx context.Context, exec ckexec.Executor, statuses []string) ([]queueRow, error) {
	plan := cksql.Expr(cksql.SQL("?.plan", tickets.Account), schema.String()).As("plan")
	q := query.From(tickets).
		Select(tickets.TicketID, tickets.Status, tickets.Priority, tickets.RequesterEmail, plan).
		Where(tickets.Status.In(statuses...)).
		OrderBy(tickets.Priority.Desc(), tickets.TicketID.Asc())
	res, err := ckexec.ScanStructs[queueRow](ctx, exec, q)
	return res.Rows, err
}

func withTickets(ctx context.Context, drv ckexec.Executor, use func(context.Context, *ckexec.Session) error) error {
	var cleanupErr error
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, tickets); err != nil {
			return struct{}{}, err
		}
		if err := insertTickets(ctx, session,
			ticketInput{101, "open", "normal", " Ana@Example.com ", `{"plan":"team","seats":12}`},
			ticketInput{102, "new", "urgent", "ben@example.com", `{"plan":"enterprise","seats":400}`},
			ticketInput{103, "pending", "high", "cy@example.com", `{"plan":"free","seats":1}`},
			ticketInput{104, "solved", "urgent", "dee@example.com", `{"plan":"team","seats":5}`},
			ticketInput{105, "open", "urgent", "eve@example.com", `{"plan":"free","seats":2}`},
		); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, use(ctx, session)
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	var result struct {
		Queue    []queueRow `json:"queue"`
		Rejected string     `json:"rejected"`
	}
	err := withTickets(ctx, drv, func(ctx context.Context, session *ckexec.Session) (err error) {
		rejected := insertTickets(ctx, session, ticketInput{106, "new", "low", "not-an-email", `{"plan":"free","seats":1}`})
		if rejected == nil {
			return errors.New("invalid email was accepted")
		}
		if !errors.Is(rejected, errInvalidEmail) {
			return rejected
		}
		result.Rejected = rejected.Error()
		result.Queue, err = queryTickets(ctx, session, []string{"new", "open"})
		return err
	})
	if err != nil {
		return err
	}
	if out, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return printJSON(out, result)
	}
	return nil
}

func exampleSettings() []query.SettingKV {
	return []query.SettingKV{
		query.Setting("async_insert", 0),
		query.Setting("allow_experimental_json_type", 1),
	}
}

func statementLabel(sql string) string {
	switch {
	case strings.HasPrefix(sql, "SELECT "):
		return "query_ticket_queue"
	case strings.HasPrefix(sql, "CREATE "):
		return "create_tickets"
	case strings.HasPrefix(sql, "INSERT "):
		return "insert_tickets"
	case strings.HasPrefix(sql, "DROP "):
		return "drop_tickets"
	default:
		return "statement"
	}
}

const capturedRows = `{
	"meta":[{"name":"ticket_id","type":"UInt32"},{"name":"status","type":"Enum8('new' = 1, 'open' = 2, 'pending' = 3, 'hold' = 4, 'solved' = 5, 'closed' = 6)"},{"name":"priority","type":"Enum8('low' = 1, 'normal' = 2, 'high' = 3, 'urgent' = 4)"},{"name":"requester_email","type":"String"},{"name":"plan","type":"String"}],
	"data":[
		{"ticket_id":102,"status":"new","priority":"urgent","requester_email":"ben@example.com","plan":"enterprise"},
		{"ticket_id":105,"status":"open","priority":"urgent","requester_email":"eve@example.com","plan":"free"},
		{"ticket_id":101,"status":"open","priority":"normal","requester_email":"ana@example.com","plan":"team"}
	],"rows":3
}`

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

type outputKey struct{}

func printJSON(w io.Writer, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(body, '\n'))
	return err
}

func capture(ctx context.Context) (payload capturePayload, err error) {
	var (
		mu         sync.Mutex
		statements []captureStatement
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stmt, ok := serveCapture(w, r)
		if !ok {
			return
		}
		mu.Lock()
		statements = append(statements, stmt)
		mu.Unlock()
	}))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:      []string{server.URL},
		DisableProxy:   true,
		DefaultFormat:  "JSON",
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return payload, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return payload, err
	}
	return capturePayload{
		Name:       exampleName,
		Title:      exampleTitle,
		Transport:  "http",
		Statements: statements,
	}, nil
}

func serveCapture(w http.ResponseWriter, r *http.Request) (captureStatement, bool) {
	queryParams := r.URL.Query()
	sql := queryParams.Get("query")
	params := map[string]string{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return captureStatement{}, false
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
			return captureStatement{}, false
		}
		sql = string(body)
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

	format := ""
	response := "Ok."
	switch {
	case strings.HasPrefix(sql, "SELECT "):
		format = cmp.Or(queryParams.Get("default_format"), "JSON")
		if trimmed, ok := strings.CutSuffix(sql, "\nFORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		} else if trimmed, ok := strings.CutSuffix(sql, " FORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		}
		response = capturedRows
		w.Header().Set("Content-Type", "application/json")
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "), strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected ClickHouse statement", http.StatusBadRequest)
		return captureStatement{}, false
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
	return captureStatement{
		Label:    statementLabel(sql),
		SQL:      sql,
		Params:   params,
		Settings: settings,
		Format:   format,
	}, true
}

func connectAndRun(ctx context.Context) (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		Database:       cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(context.WithValue(ctx, outputKey{}, os.Stdout), client)
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(os.Stdout, payload)
	}
	return connectAndRun(ctx)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
