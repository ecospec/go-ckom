package ckom

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"math"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func runtimeMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func runtimeWant[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func requireKind(t *testing.T, err error, kind ErrorKind) *Error {
	t.Helper()
	e, ok := AsClickHouseError(err)
	if !ok || e.Kind != kind {
		t.Fatalf("got %v, want %s", err, kind)
	}
	return e
}

func TestRuntimeDSN(t *testing.T) {
	for _, test := range []struct {
		dsn, user, password, database string
		protocol                      Protocol
		addrs, endpoints              []string
		tls                           bool
	}{
		{"http://u%73er:p%40ss@ch:8123/my_db?max_threads=7", "user", "p@ss", "my_db", ProtocolHTTP, nil, []string{"http://ch:8123/"}, false},
		{"https://[::1]/", "", "", "default", ProtocolHTTP, nil, []string{"https://[::1]/"}, true},
		{"clickhouse://user:pass@h1:9900,[::1]/default", "user", "pass", "default", ProtocolNative, []string{"h1:9900", "[::1]:9000"}, nil, false},
		{"clickhouses://user@h1", "user", "", "default", ProtocolNative, []string{"h1:9440"}, nil, true},
	} {
		cfg, err := ParseDSN(test.dsn)
		runtimeMust(t, err)
		runtimeWant(t, cfg.Auth.Username, test.user)
		runtimeWant(t, cfg.Auth.Password, test.password)
		runtimeWant(t, cfg.Database, test.database)
		runtimeWant(t, cfg.Protocol, test.protocol)
		runtimeWant(t, cfg.TLS.Enabled, test.tls)
		runtimeWant(t, reflect.DeepEqual(cfg.Addrs, test.addrs), true)
		runtimeWant(t, reflect.DeepEqual(cfg.Endpoints, test.endpoints), true)
		runtimeWant(t, cfg.DatabaseURL, "")
		runtimeWant(t, cfg.dsnAuth, test.user != "")
	}
	for _, dsn := range []string{
		"https:secret", "postgres://u:secret@host/", "https://u:secret@/", "https://u:secret@host:/",
		"https://u:secret@host:0/", "https://u:secret@host:65536", "https://u:secret@host:no",
		"https://u:secret@host?max_threads=%xx", "https://u:secret@host?password=secret",
		"https://u:secret@host?max_threads=1&max_threads=2", "https://u:secret@host?max_threads=%0d",
		"https://u:secret@host?max_threads=%ff", "https://u:secret@host/a%00", "https://u:secret@host/a/b",
		"https://u:secret@host#fragment", "https://u:s@ecret@host", "https://u:secret@host\n", "https://:secret@host", "https://u:secret@::1",
		"https://u:secret@[qqq]", "https://u:secret@h1,", "https://u%0d:secret@h1", "\xff",
	} {
		_, err := ParseDSN(dsn)
		e := requireKind(t, err, ErrorKindClientValidation)
		runtimeWant(t, e.Message, "invalid ClickHouse DSN")
		runtimeWant(t, e.ExecutionState, ExecutionStateNotSent)
		if e.Cause != nil || errors.Unwrap(e) != nil || strings.Contains(e.Error(), "secret") {
			t.Fatalf("unsafe error %v", e)
		}
		_, err = Open(Config{DatabaseURL: dsn})
		runtimeWant(t, err.Error(), e.Error())
	}
}

func TestRuntimeConfigMetadataValidation(t *testing.T) {
	type namedString string
	for _, bad := range []string{"invalid\r\ntext", "invalid\x00text", "invalid\x7ftext", "invalid\xfftext"} {
		for _, opt := range []Option{WithApplication(bad), WithQuotaKey(bad), WithRoles(bad), WithHeaders(map[string][]string{"X-Value": {bad}})} {
			cfg := Config{}
			opt(&cfg)
			_, err := Open(cfg)
			requireKind(t, err, ErrorKindClientValidation)
		}
		text, ok := settingText(namedString(bad))
		runtimeWant(t, text, "")
		runtimeWant(t, ok, false)
		requireKind(t, ValidateSettings(Settings{"custom_setting": bad}), ErrorKindClientValidation)
	}
	_, err := Open(Config{Roles: []string{"invalid role"}})
	requireKind(t, err, ErrorKindClientValidation)
	c := runtimeClient(t, Config{
		Application: "agent ü", QuotaKey: "quota ü", Roles: []string{"read_only"},
		Headers: map[string][]string{"X-Value": {"valid\tvalue ü"}},
	})
	runtimeWant(t, c.cfg.Headers.Get("X-Value"), "valid\tvalue ü")
	runtimeMust(t, ValidateSettings(Settings{"custom_setting": "valid text ü"}))
}

func TestRuntimeSettings(t *testing.T) {
	type small int8
	original := Settings{"MAX_THREADS": small(2), "wait_for_async_insert": false}
	got, err := MergeSettings(original, Settings{"max_threads": uint64(math.MaxUint64), "async_insert": "true", "wait_for_async_insert": true, "ratio": float32(1.5)})
	runtimeMust(t, err)
	if !reflect.DeepEqual(got, Settings{"max_threads": "18446744073709551615", "async_insert": "true", "wait_for_async_insert": "1", "ratio": "1.5"}) {
		t.Fatal(got)
	}
	copy := original.Clone()
	copy["MAX_THREADS"] = 3
	runtimeWant[any](t, original["MAX_THREADS"], small(2))
	for _, key := range []string{"Query", "QUERY_ID", "DataBase", "session_id", "session_timeout", "session_check", "role", "default_format", "user", "username", "password", "PARAM_x", "a-b"} {
		requireKind(t, ValidateSettings(Settings{key: "x"}), ErrorKindClientValidation)
	}
	for _, value := range []any{nil, []int{}, struct{}{}, map[string]int{}, math.Inf(1), math.NaN()} {
		requireKind(t, ValidateSettings(Settings{"x": value}), ErrorKindClientValidation)
	}
	for _, disable := range []any{false, 0, "0", "false"} {
		requireKind(t, ValidateSettings(Settings{"async_insert": true, "wait_for_async_insert": disable}), ErrorKindClientValidation)
	}
	requireKind(t, ValidateSettings(Settings{"X": 1, "x": 2}), ErrorKindClientValidation)
	for _, enable := range []any{true, 1, "1", "true"} {
		got, err := MergeSettings(Settings{"async_insert": enable})
		runtimeMust(t, err)
		runtimeWant[any](t, got["wait_for_async_insert"], "1")
	}
}

func TestRuntimeTLS(t *testing.T) {
	original := &tls.Config{ServerName: "initial"}
	cfg, err := (TLSConfig{Config: original, ServerName: "override", InsecureSkipVerify: true}).build()
	runtimeMust(t, err)
	runtimeWant(t, original.ServerName, "initial")
	runtimeWant(t, cfg.ServerName, "override")
	runtimeWant(t, cfg.InsecureSkipVerify, true)
	for _, c := range []TLSConfig{
		{CAFile: "/does-not-exist"}, {CAFile: "file", CAPEM: []byte("pem")},
		{CAPEM: []byte("invalid")}, {CertPEM: []byte("invalid")}, {KeyFile: "/does-not-exist"},
	} {
		_, err := c.build()
		requireKind(t, err, ErrorKindClientValidation)
	}
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	cert := server.Certificate()
	pem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	configured, err := (TLSConfig{CAPEM: pem}).build()
	runtimeMust(t, err)
	runtimeWant(t, configured.RootCAs != nil, true)
	file := filepath.Join(t.TempDir(), "ca.pem")
	runtimeMust(t, os.WriteFile(file, pem, 0600))
	_, err = (TLSConfig{CAFile: file}).build()
	runtimeMust(t, err)
}

func TestRuntimeConfigValidation(t *testing.T) {
	invalid := []Config{
		{DatabaseURL: "http://ch", Database: "other"},
		{DatabaseURL: "http://ch", Auth: Auth{Username: "other"}},
		{DatabaseURL: "http://ch", Protocol: ProtocolNative},
		{Protocol: "bad"}, {Protocol: ProtocolHTTP, Addrs: []string{"ch:9000"}},
		{Protocol: ProtocolNative, Host: "http://ch"}, {Protocol: ProtocolNative, Addrs: []string{"ch"}},
		{Host: "https://user:pass@host"}, {Host: "https://host?secret=x"}, {Host: "ftp://host"},
		{Host: "https://host", Pathname: "../bad"}, {Endpoints: []string{"http://h"}, Pathname: "path"},
		{Failover: 9}, {RequestTimeout: -1}, {Pool: PoolConfig{ReadTimeout: -time.Second}},
		{SessionMaxConcurrentRequests: -1}, {SessionID: "a b"}, {Database: "bad db"}, {DefaultHTTPFormat: "CSV"},
		{Compression: 99}, {Compression: CompressionZSTD}, {RequestCompression: CompressionZSTD},
		{Protocol: ProtocolNative, Compression: CompressionGzip}, {Protocol: ProtocolNative, RequestCompression: CompressionDeflate},
		{Auth: Auth{Mode: 9}}, {Auth: Auth{Mode: AuthBearer}}, {Auth: Auth{Username: "a:b"}},
		{Auth: Auth{BearerToken: "x y"}}, {Protocol: ProtocolNative, Auth: Auth{Mode: AuthHeaders}},
		{Protocol: ProtocolNative, Auth: Auth{Mode: AuthMTLS}},
		{Headers: map[string][]string{"Bad:Key": {"value"}}},
		{Headers: map[string][]string{"Name": {"value\rbad"}}},
		{Headers: map[string][]string{"Name": {"v"}, "name": {"v"}}},
		{Settings: Settings{"query": 1}}, {ProxyURL: &url.URL{Scheme: "gopher", Host: "proxy"}},
	}
	for i, cfg := range invalid {
		if cli, err := Open(cfg); err == nil {
			cli.Close()
			t.Fatalf("invalid config [%d] was accepted", i)
		} else {
			requireKind(t, err, ErrorKindClientValidation)
		}
	}
	for _, endpoint := range []string{"https://host", "http://host:8888", "host:9000", ":"} {
		host, port := destination(endpoint)
		if endpoint == ":" {
			runtimeWant(t, host, "")
			runtimeWant(t, port, 0)
		} else if host != "host" || port == 0 {
			t.Fatalf("%s: %s:%d", endpoint, host, port)
		}
	}
}
