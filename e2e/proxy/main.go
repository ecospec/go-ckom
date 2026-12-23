// Command proxy provides the local ClickHouse E2E HTTP topology.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	listen := flag.String("listen", cmp.Or(os.Getenv("CKOM_E2E_PROXY_LISTEN"), "127.0.0.1:13128"), "listen address")
	upstream := flag.String("upstream", cmp.Or(os.Getenv("CKOM_E2E_PROXY_UPSTREAM"), "http://127.0.0.1:18123"), "reverse proxy target")
	prefix := flag.String("prefix", cmp.Or(os.Getenv("CKOM_E2E_PROXY_PREFIX"), "/ch"), "reverse proxy path prefix")
	caFile := flag.String("ca-file", os.Getenv("CKOM_E2E_PROXY_CA_FILE"), "upstream CA PEM")
	serverName := flag.String("upstream-sni", os.Getenv("CKOM_E2E_PROXY_UPSTREAM_SNI"), "upstream TLS server name")
	readyFile := flag.String("ready-file", os.Getenv("CKOM_E2E_PROXY_READY_FILE"), "listener address readiness file")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if err := run(ctx, *listen, *upstream, *prefix, *caFile, *serverName, *readyFile); err != nil {
		stop()
		log.Fatal(err)
	}
	stop()
}

func run(ctx context.Context, listen, upstream, prefix, caFile, serverName, readyFile string) error {
	target, err := url.Parse(upstream)
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return errors.New("upstream must be an HTTP or HTTPS URL")
	}
	prefix = strings.TrimRight(prefix, "/")
	if !strings.HasPrefix(prefix, "/") || strings.ContainsAny(prefix, "?#") {
		return errors.New("prefix must be a non-root URL path")
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	if target.Scheme == "https" {
		config := &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return err
			}
			config.RootCAs = x509.NewCertPool()
			if !config.RootCAs.AppendCertsFromPEM(pem) {
				return errors.New("upstream CA file has no valid certificates")
			}
		}
		transport.TLSClientConfig = config
	}

	reverse := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Path = cmp.Or(strings.TrimPrefix(req.In.URL.Path, prefix), "/")
			req.Out.URL.RawPath, _ = strings.CutPrefix(req.In.URL.RawPath, prefix)
			req.Out.URL.RawQuery = req.In.URL.RawQuery
			req.SetURL(target)
		},
	}
	server := &http.Server{
		ReadHeaderTimeout:            5 * time.Second,
		DisableGeneralOptionsHandler: true,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodConnect:
				connect(ctx, w, r)
			case (r.Method == http.MethodGet || r.Method == http.MethodPost) &&
				(r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/")):
				reverse.ServeHTTP(w, r)
			default:
				w.Header().Set("Allow", "CONNECT, GET, POST")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		}),
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	if readyFile != "" {
		if err := publishReady(readyFile, listener.Addr().String()); err != nil {
			return err
		}
	}

	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return errors.Join(err, server.Close())
		}
		return nil
	}
}

func publishReady(name, addr string) error {
	file, err := os.CreateTemp(filepath.Dir(name), ".proxy-ready-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := fmt.Fprintln(file, addr)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), name)
}

func connect(shutdown context.Context, w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" || port == "" {
		http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	upstream, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.Host)
	if err != nil {
		http.Error(w, "CONNECT upstream unavailable", http.StatusBadGateway)
		return
	}
	defer upstream.Close()

	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "CONNECT unavailable", http.StatusInternalServerError)
		return
	}
	defer client.Close()
	stop := context.AfterFunc(shutdown, func() {
		client.Close()
		upstream.Close()
	})
	defer stop()

	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffered.Flush(); err != nil {
		return
	}

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(upstream, buffered)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, upstream)
	if tc, ok := client.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	<-copied
}
