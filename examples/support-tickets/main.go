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
	"maps"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

const (
	exampleName  = "support-tickets"
	exampleTitle = "Support ticket queue with typed validation"
)

var (
	ticketSchema = ckom.NewTableBuilder("tickets", ckom.NewMemory())
	ticketID     = ckom.AddColumn(ticketSchema, ckom.Column("ticket_id", ckom.UInt32()))
	status       = ckom.AddColumn(ticketSchema, ckom.Column("status", ckom.Enum8(
		ckom.EnumMember{Label: "new", Value: 1}, ckom.EnumMember{Label: "open", Value: 2},
		ckom.EnumMember{Label: "pending", Value: 3}, ckom.EnumMember{Label: "hold", Value: 4},
		ckom.EnumMember{Label: "solved", Value: 5}, ckom.EnumMember{Label: "closed", Value: 6},
	)))
	priority = ckom.AddColumn(ticketSchema, ckom.Column("priority", ckom.Enum8(
		ckom.EnumMember{Label: "low", Value: 1}, ckom.EnumMember{Label: "normal", Value: 2},
		ckom.EnumMember{Label: "high", Value: 3}, ckom.EnumMember{Label: "urgent", Value: 4},
	)))
	requesterEmail  = ckom.AddColumn(ticketSchema, ckom.Column("requester_email", ckom.String()))
	account         = ckom.AddColumn(ticketSchema, ckom.Column("account", ckom.JSON(ckom.JSONHintPath("plan", ckom.String()))))
	tickets         = ticketSchema.Build()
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

func insertTickets(ctx context.Context, runner ckom.Runner, rows ...ticketInput) error {
	insert := ckom.Insert(tickets)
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
		insert = insert.Values(ckom.Value(ticketID, row.ID), ckom.Value(status, row.Status),
			ckom.Value(priority, row.Priority), ckom.Value(requesterEmail, email), ckom.Value(account, doc))
	}
	return insert.Exec(ctx, runner)
}

func queryTickets(ctx context.Context, runner ckom.Runner, statuses []string) ([]queueRow, error) {
	plan := ckom.As(ckom.JSONPathExpr[string](account, "plan"), "plan")
	return ckom.From(tickets).Where(ckom.In(status, statuses)).
		OrderBy(ckom.Desc(priority), ckom.Asc(ticketID)).
		ScanStructs[queueRow](ticketID, status, priority, requesterEmail, plan).All(ctx, runner)
}

func withTickets(ctx context.Context, client *ckom.Client, use func(context.Context, *ckom.Session) error) error {
	var cleanupErr error
	_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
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
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	var result struct {
		Queue    []queueRow `json:"queue"`
		Rejected string     `json:"rejected"`
	}
	err := withTickets(ctx, client, func(ctx context.Context, session *ckom.Session) (err error) {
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

func exampleSettings() ckom.Settings {
	return ckom.Settings{"async_insert": 0, "allow_experimental_json_type": 1}
}

func statementLabel(req ckom.RecordedRequest) string {
	if req.Operation == "SELECT" {
		return "query_ticket_queue"
	}
	return strings.ToLower(req.Operation) + "_tickets"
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
	server := httptest.NewServer(http.HandlerFunc(captureResponse))
	defer server.Close()

	cfg := ckom.Config{Host: server.URL, DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: exampleSettings()}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return payload, err
	}
	recorder := ckom.NewRecordingTransport(transport)
	cfg.Transport = recorder
	client, err := ckom.Open(cfg)
	if err != nil {
		return payload, errors.Join(err, recorder.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return payload, err
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for _, req := range recorder.Requests() {
		statement := captureStatement{
			Label: statementLabel(req), SQL: req.SQL, Format: req.Format,
			Params: map[string]string{}, Settings: map[string]string{},
		}
		maps.Copy(statement.Params, req.HTTPParams)
		for key, value := range req.Settings {
			statement.Settings[key] = fmt.Sprint(value)
		}
		if req.Body != "" {
			statement.SQL += "\n" + req.Body
		}
		payload.Statements = append(payload.Statements, statement)
	}
	return payload, nil
}

func captureResponse(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = r.PostForm.Get("query")
		} else {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
	}
	response := "Ok."
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "FORMAT JSON"):
		response = capturedRows
		w.Header().Set("Content-Type", "application/json")
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "), strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected ClickHouse statement", http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func connectAndRun(ctx context.Context) (err error) {
	client, err := ckom.Open(ckom.Config{
		Host: cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Auth: ckom.Auth{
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

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if *captureJSON {
		var payload capturePayload
		payload, err = capture(ctx)
		if err == nil {
			err = printJSON(os.Stdout, payload)
		}
	} else {
		err = connectAndRun(ctx)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
