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
	"os"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

const exampleName = "asof-price"
const exampleTitle = "Latest quote with ASOF JOIN"

type tradePrice struct {
	TradeID uint32                        `db:"trade_id" json:"tradeId"`
	Symbol  string                        `db:"symbol" json:"symbol"`
	Price   cktype.Option[cktype.Decimal] `db:"price" json:"price"`
	Matched bool                          `db:"matched" json:"matched"`
}

func tradePrices(ctx context.Context, client *ckom.Client) ([]tradePrice, error) {
	tradeBuilder := ckom.NewTableBuilder("trades", ckom.NewMemory())
	tradeID := ckom.AddColumn(tradeBuilder, ckom.Column("trade_id", ckom.UInt32()))
	tradeSymbol := ckom.AddColumn(tradeBuilder, ckom.Column("symbol", ckom.String()))
	tradeTime := ckom.AddColumn(tradeBuilder, ckom.Column("trade_time", ckom.DateTime64(3, "UTC")))
	trades := tradeBuilder.Build()

	quoteBuilder := ckom.NewTableBuilder("quotes", ckom.NewMemory())
	quoteSymbol := ckom.AddColumn(quoteBuilder, ckom.Column("symbol", ckom.String()))
	quoteTime := ckom.AddColumn(quoteBuilder, ckom.Column("quote_time", ckom.DateTime64(3, "UTC")))
	price := ckom.AddColumn(quoteBuilder, ckom.Column("price", ckom.Decimal(20, 5)))
	quotes := quoteBuilder.Build()

	atSecond := func(second int) (cktype.DateTime64, error) {
		return cktype.NewDateTime64(time.Date(2026, time.January, 1, 10, 0, second, 0, time.UTC), 3)
	}
	var cleanupErr error
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]tradePrice, error) {
		for _, table := range []ckom.AnyTable{trades, quotes} {
			if err := session.CreateTemporaryTable(ctx, table); err != nil {
				return nil, err
			}
		}

		tradeInsert := ckom.Insert(trades)
		for _, row := range []struct {
			id     uint32
			symbol string
			second int
		}{
			{6, "BTCUSD", -1}, {4, "ETHUSD", 5}, {2, "BTCUSD", 5}, {8, "ETHUSD", 10},
			{5, "DOGEUSD", 20}, {1, "BTCUSD", 0}, {7, "BTCUSD", 30}, {3, "BTCUSD", 10},
		} {
			at, err := atSecond(row.second)
			if err != nil {
				return nil, err
			}
			tradeInsert = tradeInsert.Values(ckom.Value(tradeID, row.id),
				ckom.Value(tradeSymbol, row.symbol), ckom.Value(tradeTime, at))
		}
		if err := tradeInsert.Exec(ctx, session); err != nil {
			return nil, fmt.Errorf("seed trades: %w", err)
		}

		quoteInsert := ckom.Insert(quotes)
		for _, row := range []struct {
			symbol string
			second int
			price  string
		}{
			{"BTCUSD", 60, "99999.99999"}, {"ETHUSD", 10, "3510.54321"},
			{"BTCUSD", 0, "65000.00001"}, {"ETHUSD", 3, "3500.12345"}, {"BTCUSD", 10, "65010.00002"},
		} {
			at, err := atSecond(row.second)
			if err != nil {
				return nil, err
			}
			decimal, err := cktype.ParseDecimal(row.price)
			if err != nil {
				return nil, err
			}
			quoteInsert = quoteInsert.Values(ckom.Value(quoteSymbol, row.symbol),
				ckom.Value(quoteTime, at), ckom.Value(price, decimal))
		}
		if err := quoteInsert.Exec(ctx, session); err != nil {
			return nil, fmt.Errorf("seed quotes: %w", err)
		}

		query, scope := ckom.From(trades).AsofLeftJoinScoped(quotes,
			ckom.And(ckom.EqExpr(tradeSymbol, quoteSymbol), ckom.GteExpr(tradeTime, quoteTime)),
			ckom.WithMatchMarker("quote_present"))
		return query.OrderBy(ckom.Asc(tradeID)).ScanStructs[tradePrice](tradeID,
			ckom.As(tradeSymbol, "symbol"), ckom.JoinedNullable(scope, price),
			ckom.As(scope.IsMatched(), "matched")).All(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	rows, err := tradePrices(ctx, client)
	if err != nil || len(rows) == 0 {
		return err
	}
	return printJSON(rows)
}

type capturePayload struct {
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Transport  string              `json:"transport"`
	Statements []capturedStatement `json:"statements"`
}

type capturedStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

func capture(ctx context.Context) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()

	cfg := ckom.Config{Host: server.URL, DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: exampleSettings()}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return payload, err
	}
	recording := ckom.NewRecordingTransport(transport)
	cfg.Transport = recording
	client, err := ckom.Open(cfg)
	if err != nil {
		return payload, errors.Join(err, recording.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return payload, err
	}
	labels := []string{"create trades", "create quotes", "insert trades", "insert quotes", "match trade prices", "drop quotes", "drop trades"}
	requests := recording.Requests()
	if len(requests) != len(labels) {
		return payload, fmt.Errorf("captured %d statements, want %d", len(requests), len(labels))
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for i, req := range requests {
		statement := capturedStatement{Label: labels[i], SQL: req.SQL, Format: req.Format,
			Params: map[string]string{}, Settings: make(map[string]string, len(req.Settings))}
		if req.Body != "" {
			statement.SQL += "\n" + req.Body
		}
		maps.Copy(statement.Params, req.HTTPParams)
		for key, value := range req.Settings {
			statement.Settings[key] = fmt.Sprint(value)
		}
		payload.Statements = append(payload.Statements, statement)
	}
	return payload, nil
}

func serveCapture(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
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

	reply := func() string {
		switch {
		case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "\nFORMAT JSON"):
			w.Header().Set("Content-Type", "application/json")
			return `{"meta":[{"name":"trade_id","type":"UInt32"},{"name":"symbol","type":"String"},{"name":"price","type":"Nullable(Decimal(20, 5))"},{"name":"matched","type":"UInt8"}],"data":[],"rows":0}`
		case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
			strings.HasPrefix(sql, "INSERT INTO "),
			strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
			return "Ok.\n"
		default:
			return ""
		}
	}()
	if reply == "" {
		http.Error(w, fmt.Sprintf("unexpected ClickHouse statement: %q", sql), http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, reply); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func exampleSettings() ckom.Settings {
	return ckom.Settings{"async_insert": 0}
}

func printJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Println(string(data))
	return err
}

func runLive(ctx context.Context) (err error) {
	client, err := ckom.Open(ckom.Config{
		Host:     cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Database: cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckom.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(ctx, client)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print the example's recorded SQL and parameters without ClickHouse")
	flag.Parse()
	ctx := context.Background()

	if *captureJSON {
		payload, err := capture(ctx)
		if err == nil {
			err = printJSON(payload)
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := runLive(ctx); err != nil {
		log.Fatal(err)
	}
}
