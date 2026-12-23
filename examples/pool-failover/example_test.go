package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ecospec/go-ckom/ckexec/ckhttp"
)

func TestPoolFailoverOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			_, _ = fmt.Fprint(w, "Ok.\n")
			return
		}
		_, _ = fmt.Fprint(w, `{"meta":[{"name":"ready","type":"UInt8"},{"name":"node","type":"String"},{"name":"database","type":"String"}],"data":[{"ready":1,"node":"n1","database":"default"}],"rows":1}`)
	}))
	defer srv.Close()

	cfg := poolConfig(ckhttp.Config{Endpoints: []string{srv.URL}, Database: "default", DisableProxy: true}, ckhttp.FailoverInOrder)
	res, err := demonstrate(t.Context(), cfg)
	if err != nil || res.Node != "n1" {
		t.Fatalf("demonstrate = %+v, err = %v", res, err)
	}
}
