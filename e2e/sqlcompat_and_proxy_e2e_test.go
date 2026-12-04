//go:build e2e

package e2e_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func sqlcp_openDB(t *testing.T, client *ckom.Client) *sql.DB {
	t.Helper()
	db, err := sqlcompat.OpenDB(client, sqlcompat.WithSettings(ckom.Settings{"async_insert": 0}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func sqlcp_dropWithDB(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
			t.Error(err)
		}
	})
}

func TestSQLCompatParametersAndColumnTypes(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		db := sqlcp_openDB(t, client)
		name := uniqueTempName("sqlcp_metadata")
		sqlcp_dropWithDB(t, db, name)
		if _, err := db.ExecContext(ctx, "CREATE TABLE "+name+" (id UInt32, label Nullable(String), amount Decimal(12, 2), code FixedString(4)) ENGINE = MergeTree ORDER BY id"); err != nil {
			t.Fatal(err)
		}
		amount := cktype.MustParseDecimal("12.34")
		if _, err := db.ExecContext(ctx, "INSERT INTO "+name+" SELECT ?, ?, ?, toFixedString(?, 4)", uint32(7), nil, amount, "ABCD"); err != nil {
			t.Fatal(err)
		}
		var positional, named string
		if err := db.QueryRowContext(ctx, "SELECT concat($2, $1)", "-tail", "head").Scan(&positional); err != nil || positional != "head-tail" {
			t.Fatalf("numbered parameters = %q (error: %v)", positional, err)
		}
		if err := db.QueryRowContext(ctx, "SELECT concat(@head, @tail)", sql.Named("tail", "-tail"), sql.Named("head", "head")).Scan(&named); err != nil || named != positional {
			t.Fatalf("named parameters = %q (error: %v)", named, err)
		}

		rows, err := db.QueryContext(ctx, "SELECT id, label, amount, code FROM "+name+" WHERE id = @id", sql.Named("id", uint32(7)))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		if err != nil {
			t.Fatal(err)
		}
		want := []struct {
			name, chType string
			scan         reflect.Type
			nullable     bool
		}{
			{"id", "UInt32", reflect.TypeFor[int64](), false},
			{"label", "Nullable(String)", reflect.TypeFor[*string](), true},
			{"amount", "Decimal(12, 2)", reflect.TypeFor[string](), false},
			{"code", "FixedString(4)", reflect.TypeFor[string](), false},
		}
		if len(cols) != len(want) {
			t.Fatalf("got %d columns, want %d", len(cols), len(want))
		}
		for i, col := range cols {
			expect := want[i]
			nullable, supported := col.Nullable()
			if col.Name() != expect.name || col.DatabaseTypeName() != expect.chType || col.ScanType() != expect.scan ||
				!supported || nullable != expect.nullable {
				t.Errorf("column %d: name=%q type=%q scan=%v nullable=%t supported=%t",
					i, col.Name(), col.DatabaseTypeName(), col.ScanType(), nullable, supported)
			}
		}
		if precision, scale, ok := cols[2].DecimalSize(); !ok || precision != 12 || scale != 2 {
			t.Errorf("DecimalSize = (%d, %d, %t)", precision, scale, ok)
		}
		if length, ok := cols[3].Length(); !ok || length != 4 {
			t.Errorf("FixedString Length = (%d, %t)", length, ok)
		}
		if !rows.Next() {
			t.Fatalf("missing data row: %v", rows.Err())
		}
		var id int64
		var label sql.NullString
		var readAmount cktype.Decimal
		var code string
		if err := rows.Scan(&id, &label, &readAmount, &code); err != nil || id != 7 || label.Valid || !readAmount.Equal(amount) || code != "ABCD" {
			t.Fatalf("row = (%d, %v, %s, %q), error = %v", id, label, readAmount, code, err)
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("unexpected data rows or tail error: %v", rows.Err())
		}
	})
}

func TestSQLCompatGooseStyleMigrations(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		db := sqlcp_openDB(t, client)
		versions := uniqueTempName("sqlcp_schema_migrations")
		table := uniqueTempName("sqlcp_migrated")
		sqlcp_dropWithDB(t, db, versions)
		sqlcp_dropWithDB(t, db, table)
		tx, err := db.BeginTx(ctx, nil)
		if protocol == ckom.ProtocolNative {
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, "CREATE TABLE ignored (id UInt64) ENGINE = Memory"); !errors.Is(err, sqlcompat.ErrTransactionsUnsupported) {
				t.Fatalf("transactional DDL = %v", err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, sqlcompat.ErrTransactionsUnsupported) {
			t.Fatalf("BeginTx = %v, want sqlcompat.ErrTransactionsUnsupported", err)
		}
		if _, err := db.ExecContext(ctx, "CREATE TABLE "+versions+" (version_id Int64, is_applied UInt8) ENGINE = MergeTree ORDER BY version_id"); err != nil {
			t.Fatal(err)
		}
		for i, ddl := range []string{
			"CREATE TABLE " + table + " (id UInt32) ENGINE = MergeTree ORDER BY id",
			"ALTER TABLE " + table + " ADD COLUMN title String DEFAULT 'migrated'",
		} {
			version := int64(i + 1)
			if _, err := db.ExecContext(ctx, ddl); err != nil {
				t.Fatalf("apply migration %d: %v", version, err)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO "+versions+" SELECT @version, @applied",
				sql.Named("version", version), sql.Named("applied", uint8(1))); err != nil {
				t.Fatalf("record migration %d: %v", version, err)
			}
		}

		var count, first, latest int64
		if err := db.QueryRowContext(ctx, "SELECT count(), min(version_id), max(version_id) FROM "+versions+
			" WHERE is_applied = 1").Scan(&count, &first, &latest); err != nil || count != 2 || first != 1 || latest != 2 {
			t.Fatalf("applied count=%d first=%d latest=%d (error: %v)", count, first, latest, err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO "+table+" (id) SELECT ?", uint32(1)); err != nil {
			t.Fatal(err)
		}
		var title string
		if err := db.QueryRowContext(ctx, "SELECT title FROM "+table+" WHERE id = 1").Scan(&title); err != nil || title != "migrated" {
			t.Fatalf("migrated schema returned title %q (error: %v)", title, err)
		}
	})
}

func TestProxyAndTLSTransports(t *testing.T) {
	skipIfNoProxy(t)
	user := os.Getenv("CKOM_E2E_USER")
	proxy, err := url.Parse(os.Getenv("CKOM_E2E_PROXY_URL"))
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range []struct {
		name, user string
		open       func(testing.TB, ...ckom.Option) *ckom.Client
		sqlDB      bool
		upload     bool
	}{
		{"https", user, newHTTPSClient, true, false},
		{"native-tls", user, newNativeTLSClient, true, false},
		{"mtls", os.Getenv("CKOM_E2E_MTLS_USER"), newMTLSHTTPClient, false, false},
		{"connect", user, newProxyConnectClient, false, true},
		{"reverse", user, newReverseProxyClient, true, true},
	} {
		t.Run(lane.name, func(t *testing.T) {
			var opts []ckom.Option
			if lane.name == "connect" {
				opts = append(opts, ckom.WithDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != proxy.Host {
						return nil, fmt.Errorf("CONNECT transport tried to dial %s instead of proxy %s", address, proxy.Host)
					}
					return (&net.Dialer{}).DialContext(ctx, network, address)
				}))
			}
			client := lane.open(t, opts...)
			ctx := t.Context()
			if err := checkConnection(ctx, client); err != nil {
				t.Fatal(err)
			}
			var actual string
			if err := scanOne(ctx, client, cksql.Raw("SELECT currentUser()"), &actual); err != nil || actual != lane.user {
				t.Fatalf("currentUser() = %q, want %q (error: %v)", actual, lane.user, err)
			}
			if lane.sqlDB {
				db := sqlcp_openDB(t, client)
				if err := db.QueryRowContext(ctx, "SELECT concat(currentUser(), @suffix)", sql.Named("suffix", "/sql")).
					Scan(&actual); err != nil || actual != lane.user+"/sql" {
					t.Fatalf("database/sql identity = %q (error: %v)", actual, err)
				}
			}
			if lane.upload {
				sqlcp_streamProxyBatch(t, client)
			}
		})
	}
}

func sqlcp_streamProxyBatch(t *testing.T, client *ckom.Client) {
	t.Helper()
	client = client.WithSettings(ckom.Settings{"async_insert": 0})
	ctx := t.Context()
	name := uniqueTempName("sqlcp_proxy_upload")
	builder := ckom.NewTableBuilder(name, ckom.NewMergeTree())
	id := addColumn(builder, "id", ckom.UInt64())
	value := addColumn(builder, "value", ckom.String())
	table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Exec(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
			t.Error(err)
		}
	})
	if err := client.CreateTable(ctx, table); err != nil {
		t.Fatal(err)
	}
	const blockRows = 512
	body := strings.Repeat("proxy-body-", 64)
	if err := seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
		for i := range 3 * blockRows {
			if err := batch.AppendRow(uint64(i), body+fmt.Sprint(i)); err != nil {
				return err
			}
			if (i+1)%blockRows == 0 && i+1 < 3*blockRows {
				if err := batch.Flush(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	i := 0
	for row, err := range ckom.From(table).OrderBy(ckom.Asc(id)).Select2(id, value).Stream(ctx, client) {
		if err != nil {
			t.Fatal(err)
		}
		if row.V1 != uint64(i) || row.V2 != body+fmt.Sprint(i) {
			t.Fatalf("row %d returned id=%d value length=%d", i, row.V1, len(row.V2))
		}
		i++
	}
	if i != 3*blockRows {
		t.Fatalf("streamed %d rows, want %d", i, 3*blockRows)
	}
}

func TestProxyAndTLSRejectsInvalidCredentials(t *testing.T) {
	skipIfNoProxy(t)
	for _, lane := range []struct {
		name string
		open func(testing.TB, ...ckom.Option) *ckom.Client
	}{
		{"https", newHTTPSClient},
		{"native-tls", newNativeTLSClient},
	} {
		t.Run(lane.name+"/wrong-password", func(t *testing.T) {
			client := lane.open(t, func(cfg *ckom.Config) {
				cfg.Auth.Password = "CKOM_E2E_PROXY_WRONG_PASSWORD_80E2"
			})
			err := scanOne(t.Context(), client, cksql.Raw("SELECT currentUser()"), new(string))
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.ClickHouseCode != 516 {
				t.Fatalf("bad credentials returned %v", err)
			}
		})
	}
	for _, fault := range []struct {
		name  string
		apply ckom.Option
		match func(error) bool
	}{
		{"untrusted-ca", func(cfg *ckom.Config) {
			cfg.TLS.CAFile = ""
			cfg.TLS.Config = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: x509.NewCertPool()}
		}, func(err error) bool {
			_, ok := errors.AsType[x509.UnknownAuthorityError](err)
			return ok
		}},
		{"wrong-san", func(cfg *ckom.Config) {
			cfg.TLS.ServerName = "wrong-e2e-san.invalid"
		}, func(err error) bool {
			_, ok := errors.AsType[x509.HostnameError](err)
			return ok
		}},
	} {
		t.Run("https/"+fault.name, func(t *testing.T) {
			client := newHTTPSClient(t, fault.apply)
			handshake := make(chan error, 1)
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				TLSHandshakeDone: func(_ tls.ConnectionState, err error) { handshake <- err },
			})
			err := scanOne(ctx, client, cksql.Raw("SELECT currentUser()"), new(string))
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.HTTPStatus != 0 {
				t.Fatalf("TLS rejection returned %v", err)
			}
			select {
			case cause := <-handshake:
				if !fault.match(cause) {
					t.Fatalf("unexpected TLS verification error: %v", cause)
				}
			default:
				t.Fatal("no TLS handshake attempted")
			}
		})
	}

	t.Run("mtls/missing-client-cert", func(t *testing.T) {
		client := newMTLSHTTPClient(t, func(cfg *ckom.Config) {
			cfg.TLS.CertFile, cfg.TLS.KeyFile = "", ""
		})
		err := scanOne(t.Context(), client, cksql.Raw("SELECT currentUser()"), new(string))
		e, ok := errors.AsType[*ckom.Error](err)
		if !ok || e.Kind != ckom.ErrorKindRequestFailed ||
			(e.ClickHouseCode != 516 && e.HTTPStatus != http.StatusUnauthorized && e.HTTPStatus != http.StatusForbidden && e.HTTPStatus != 0) {
			t.Fatalf("missing client certificate returned %v", err)
		}
	})
}

func TestProxyAndTLSClientStripsSpoofedAuth(t *testing.T) {
	skipIfNoProxy(t)
	const userHeader, keyHeader = "X-ClickHouse-User", "X-ClickHouse-Key"
	spoofedUser, spoofedKey := "ckom_e2e_spoofed_user", "CKOM_E2E_SPOOFED_KEY"
	user := os.Getenv("CKOM_E2E_USER")

	for _, lane := range []struct {
		name string
		open func(testing.TB, ...ckom.Option) *ckom.Client
	}{
		{"reverse", newReverseProxyClient},
		{"https", newHTTPSClient},
	} {
		t.Run(lane.name, func(t *testing.T) {
			client := lane.open(t)
			headers := make(http.Header)
			headers.Set(userHeader, spoofedUser)
			headers.Set(keyHeader, spoofedKey)
			headers.Set("Authorization", "Bearer spoofed.jwt.token")
			rows, err := client.QueryRaw(t.Context(), "SELECT currentUser()", ckom.WithExecHeaders(headers))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var actual string
			if !rows.Next() {
				t.Fatalf("missing currentUser(): %v", rows.Err())
			}
			if err := rows.ScanRow(&actual); err != nil || actual != user {
				t.Fatalf("currentUser() = %q, want %q (error: %v)", actual, user, err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected query tail: %v", rows.Err())
			}
		})
	}
}

func TestSQLCompatNativeInsertBatch(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		if protocol != ckom.ProtocolNative {
			return
		}
		ctx := t.Context()
		db := sqlcp_openDB(t, client)
		name := uniqueTempName("sqlcp_batch")
		sqlcp_dropWithDB(t, db, name)
		if _, err := db.ExecContext(ctx, "CREATE TABLE "+name+" (id UInt64, label Nullable(String)) ENGINE = Memory"); err != nil {
			t.Fatal(err)
		}
		count := func(want uint64) {
			t.Helper()
			var got uint64
			if err := db.QueryRowContext(ctx, "SELECT count() FROM "+name).Scan(&got); err != nil || got != want {
				t.Fatalf("count = %d, %v, want %d", got, err, want)
			}
		}
		for _, commit := range []bool{false, true} {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			insert := "INSERT INTO " + name + " VALUES ($2, $1)"
			args := func(id any, label any) []any { return []any{label, id} }
			if commit {
				insert = "INSERT INTO " + name + " (label, id) VALUES (@label, {id:UInt64})"
				args = func(id any, label any) []any { return []any{sql.Named("id", id), sql.Named("label", label)} }
			}
			stmt, err := tx.PrepareContext(ctx, insert)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []uint64{1, 2, 3} {
				result, err := stmt.ExecContext(ctx, args(id, nil)...)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); n != 1 || err != nil {
					t.Fatalf("RowsAffected = %d, %v", n, err)
				}
			}
			if _, err := stmt.ExecContext(ctx, args(-1, "invalid")...); err == nil {
				t.Fatal("negative id accepted")
			}
			if err := stmt.Close(); err != nil {
				t.Fatal(err)
			}
			count(0)
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				count(3)
			} else if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		connector, err := sqlcompat.NewConnector(client)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := connector.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{}); err != nil {
			t.Fatal(err)
		}
		stmt, err := conn.(driver.ConnPrepareContext).PrepareContext(ctx, "INSERT INTO "+name+" (id) VALUES (?)")
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		if _, err := stmt.Exec([]driver.Value{uint64(4)}); err != nil {
			t.Fatal(err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		count(3)
	})
}
