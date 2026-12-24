//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	ckchgo "github.com/ecospec/go-ckom/ckexec/chgo"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/query"
)

type (
	e2eExec interface {
		ckexec.Executor
		ckexec.BatchExecutor
		ckexec.SessionExecutor
		Ping(context.Context) error
		Close() error
	}
	ddlTable interface {
		TableName() string
		Validate() error
		CreateDDL(...bool) (string, error)
		DropDDL(...bool) (string, error)
	}
)

var (
	e2eSettings []query.SettingKV
	identSeq    atomic.Uint64
)

func TestMain(m *testing.M) {
	if e2eEnabled() {
		if err := prepareE2E(); err != nil {
			log.Fatalf("ClickHouse E2E setup failed: %v", err)
		}
	}
	os.Exit(m.Run())
}
func e2eEnabled() bool { return os.Getenv("CKOM_E2E") == "1" || os.Getenv("CKOM_E2E_HTTP_URL") != "" }
func e2eDB() string    { return cmp.Or(os.Getenv("CKOM_E2E_DATABASE"), "ck_orm_e2e") }
func e2eUser() string  { return cmp.Or(os.Getenv("CKOM_E2E_USER"), "default") }
func e2ePass() string  { return os.Getenv("CKOM_E2E_PASSWORD") }

func v2Opts(proto clickhouse.Protocol, db string) (*clickhouse.Options, []clickhousev2.Option) {
	opt := &clickhouse.Options{Protocol: proto, Auth: clickhouse.Auth{Database: db, Username: e2eUser(), Password: e2ePass()}}
	if proto == clickhouse.HTTP {
		raw := os.Getenv("CKOM_E2E_HTTP_URL")
		addr, path := strings.TrimPrefix(strings.TrimPrefix(raw, "http://"), "https://"), ""
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			addr, path = u.Host, strings.TrimPrefix(u.Path, "/")
		}
		opt.Addr, opt.HttpUrlPath = []string{addr}, path
		opt.TransportFunc = func(b *http.Transport) (http.RoundTripper, error) { b.Proxy = nil; return b, nil }
	} else {
		opt.Addr = []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")}
	}
	return opt, []clickhousev2.Option{clickhousev2.WithTimeout(30 * time.Second), clickhousev2.WithSettings(slices.Clone(e2eSettings)...)}
}

func prepareE2E() error {
	if os.Getenv("CKOM_E2E_HTTP_URL") == "" || os.Getenv("CKOM_E2E_NATIVE_ADDR") == "" {
		return fmt.Errorf("missing CKOM_E2E_HTTP_URL or CKOM_E2E_NATIVE_ADDR")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opt, opts := v2Opts(clickhouse.Native, "default")
	nc, err := clickhousev2.Open(opt, opts...)
	if err != nil {
		return err
	}
	defer func() { _ = nc.Close() }()
	ver, err := ckexec.Scalar[string](ctx, nc, query.CompiledPlan{Statement: "SELECT version()"})
	if err != nil {
		return err
	}
	if plan, err := cksql.SQL("CREATE DATABASE IF NOT EXISTS ?", cksql.Ident(e2eDB())).ToSQL(); err != nil {
		return err
	} else {
		_, _ = ckexec.Run(ctx, nc, plan)
	}
	sRes, err := ckexec.ScanStructs[struct {
		Name string `ch:"name"`
	}](ctx, nc, query.CompiledPlan{Statement: "SELECT name FROM system.settings"})
	if err != nil {
		return err
	}
	avail := make(map[string]bool, len(sRes.Rows))
	for _, r := range sRes.Rows {
		avail[r.Name] = true
	}
	e2eSettings = []query.SettingKV{query.Setting("async_insert", 0)}
	for _, k := range []string{"allow_experimental_json_type", "enable_json_type", "allow_experimental_dynamic_type", "enable_dynamic_type"} {
		if avail[k] {
			e2eSettings = append(e2eSettings, query.Setting(k, 1))
		}
	}
	log.Printf("ClickHouse E2E ready: version=%s db=%s", ver, e2eDB())
	return nil
}

func openV2(t *testing.T, proto clickhouse.Protocol, extra ...clickhousev2.Option) *clickhousev2.Driver {
	t.Helper()
	if !e2eEnabled() {
		t.Skip("set CKOM_E2E=1 or CKOM_E2E_HTTP_URL to run live E2E")
	}
	opt, opts := v2Opts(proto, e2eDB())
	c, err := clickhousev2.Open(opt, append(opts, extra...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
func openChGo(t *testing.T) *ckchgo.Driver {
	t.Helper()
	if !e2eEnabled() {
		t.Skip("set CKOM_E2E=1 or CKOM_E2E_HTTP_URL to run live E2E")
	}
	c, err := ckchgo.Open(t.Context(), chpool.Options{
		ClientOptions: ch.Options{Address: os.Getenv("CKOM_E2E_NATIVE_ADDR"), Database: e2eDB(), User: e2eUser(), Password: e2ePass()},
	}, ckchgo.WithTimeout(30*time.Second), ckchgo.WithSettings(slices.Clone(e2eSettings)...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
func uid(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, identSeq.Add(1), hex.EncodeToString(b[:]))
}
func createTable(t *testing.T, drv ckexec.Executor, tbl ddlTable) {
	t.Helper()
	ddl, err := tbl.CreateDDL()
	if err = cmp.Or(tbl.Validate(), err); err != nil {
		t.Fatal(err)
	}
	drop, _ := tbl.DropDDL(true)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = ckexec.Run(ctx, drv, query.CompiledPlan{Statement: drop + " SYNC"})
	})
	if _, err := ckexec.Run(t.Context(), drv, query.CompiledPlan{Statement: ddl}); err != nil {
		t.Fatal(err)
	}
}
