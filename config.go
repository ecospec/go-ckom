package ckom

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type Protocol string

const (
	ProtocolNative Protocol = "native"
	ProtocolHTTP   Protocol = "http"
)

type FailoverStrategy uint8

const (
	FailoverInOrder FailoverStrategy = iota
	FailoverRoundRobin
	FailoverRandom
)

type Compression uint8

const (
	CompressionNone Compression = iota
	CompressionLZ4
	CompressionGzip
	CompressionDeflate
	CompressionZSTD
)

type AuthMode uint8

const (
	AuthAuto AuthMode = iota
	AuthBasic
	AuthHeaders
	AuthBearer
	AuthMTLS
)

type Auth struct {
	Mode                            AuthMode
	Username, Password, BearerToken string
	GetJWT                          func(context.Context) (string, error)
}

func (a Auth) set() bool {
	return a.Mode != AuthAuto || a.Username != "" || a.Password != "" || a.BearerToken != "" || a.GetJWT != nil
}

func (a Auth) validate() error {
	if a.Mode > AuthMTLS || (a.Password != "" && a.Username == "") ||
		strings.ContainsFunc(a.Username+a.Password, unicode.IsControl) ||
		!utf8.ValidString(a.Username+a.Password) ||
		(a.BearerToken != "" && (a.GetJWT != nil || strings.ContainsFunc(a.BearerToken, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }))) ||
		(a.Mode == AuthBearer && a.BearerToken == "" && a.GetJWT == nil) ||
		(strings.Contains(a.Username, ":") && (a.Mode == AuthBasic || a.Mode == AuthAuto)) {
		return invalidConfig("invalid ClickHouse credentials")
	}
	return nil
}

type TLSConfig struct {
	Config                      *tls.Config
	Enabled, InsecureSkipVerify bool
	ServerName                  string
	CAFile, CertFile, KeyFile   string
	CAPEM, CertPEM, KeyPEM      []byte
}

func (c TLSConfig) build() (*tls.Config, error) {
	if c.Config == nil && !c.Enabled && !c.InsecureSkipVerify && c.ServerName == "" &&
		c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" && len(c.CAPEM)+len(c.CertPEM)+len(c.KeyPEM) == 0 {
		return nil, nil
	}
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.Config != nil {
		t = c.Config.Clone()
	}
	t.InsecureSkipVerify = t.InsecureSkipVerify || c.InsecureSkipVerify
	t.ServerName = cmp.Or(c.ServerName, t.ServerName)
	load := func(file string, pem []byte) ([]byte, error) {
		if file == "" {
			return pem, nil
		}
		if len(pem) != 0 {
			return nil, errors.New("TLS file and PEM options are mutually exclusive")
		}
		return os.ReadFile(file)
	}
	ca, err := load(c.CAFile, c.CAPEM)
	if err != nil {
		return nil, invalidConfig("could not read TLS CA")
	}
	if c.CAFile != "" || len(ca) != 0 {
		if t.RootCAs != nil {
			t.RootCAs = t.RootCAs.Clone()
		} else {
			t.RootCAs, err = x509.SystemCertPool()
			if err != nil {
				return nil, invalidConfig("could not read system TLS roots")
			}
		}
		if !t.RootCAs.AppendCertsFromPEM(ca) {
			return nil, invalidConfig("invalid TLS CA PEM")
		}
	}
	cert, certErr := load(c.CertFile, c.CertPEM)
	key, keyErr := load(c.KeyFile, c.KeyPEM)
	if certErr != nil || keyErr != nil {
		return nil, invalidConfig("could not read TLS client key pair")
	}
	if c.CertFile != "" || c.KeyFile != "" || len(cert)+len(key) != 0 {
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			return nil, invalidConfig("invalid TLS client key pair")
		}
		t.Certificates = append(t.Certificates[:len(t.Certificates):len(t.Certificates)], pair)
	}
	return t, nil
}

type PoolConfig struct {
	MaxOpenConns, MaxIdleConns                                           int
	ConnMaxLifetime, ConnMaxIdleTime                                     time.Duration
	MaxIdleConnsPerHost, MaxConnsPerHost                                 int
	DialTimeout, ReadTimeout, TLSHandshakeTimeout, ResponseHeaderTimeout time.Duration
}

type Settings map[string]any

func (s Settings) Clone() Settings { return maps.Clone(s) }

func invalidConfig(message string) *Error {
	return newError(ErrorKindClientValidation, ExecutionStateNotSent, message, nil)
}

func validPlainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 127 })
}

func settingText(value any) (string, bool) {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		if validPlainText(v.String()) {
			return v.String(), true
		}
	case reflect.Bool:
		if v.Bool() {
			return "1", true
		}
		return "0", true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), true
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		return strconv.FormatFloat(f, 'g', -1, v.Type().Bits()), !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return "", false
}

func validSettingKey(key string) bool {
	switch key {
	case "query", "query_id", "database", "session_id", "session_timeout", "session_check", "role", "default_format", "user", "username", "password":
		return false
	}
	return !strings.HasPrefix(key, "param_") && sqllex.ValidateIdentifier(key) == nil
}

func settingFlag(value any) (bool, bool) {
	text, _ := settingText(value)
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "true", "1":
		return true, true
	case "false", "0", "-0":
		return false, true
	}
	return false, false
}

func ValidateSettings(settings Settings) error {
	_, err := MergeSettings(settings)
	return err
}

func mergeSettingLayers(layers ...Settings) (Settings, error) {
	out := make(Settings)
	for _, layer := range layers {
		seen := make(map[string]struct{}, len(layer))
		for key, value := range layer {
			key = strings.ToLower(key)
			if _, exists := seen[key]; exists || !validSettingKey(key) {
				return nil, invalidConfig("invalid, duplicate or reserved setting name")
			}
			seen[key] = struct{}{}
			text, ok := settingText(value)
			if !ok {
				return nil, invalidConfig("invalid setting value")
			}
			out[key] = text
		}
	}
	return out, nil
}

func MergeSettings(layers ...Settings) (Settings, error) {
	out, err := mergeSettingLayers(layers...)
	if err != nil {
		return nil, err
	}
	if enabled, _ := settingFlag(out["async_insert"]); enabled {
		if wait, explicit := settingFlag(out["wait_for_async_insert"]); explicit && !wait {
			return nil, invalidConfig("async_insert requires wait_for_async_insert")
		}
		out["wait_for_async_insert"] = "1"
	}
	return out, nil
}

type Config struct {
	Protocol                                              Protocol
	DatabaseURL                                           string
	Endpoints                                             []string
	Host, Pathname                                        string
	Addrs                                                 []string
	Database                                              string
	Auth                                                  Auth
	TLS                                                   TLSConfig
	Pool                                                  PoolConfig
	Failover                                              FailoverStrategy
	Compression, RequestCompression                       Compression
	ZSTDCompress                                          func(dst, src []byte) ([]byte, error)
	ZSTDDecompress                                        func(dst, src []byte, uncompressedSize int) ([]byte, error)
	RequestTimeout                                        time.Duration
	Application                                           string
	Roles                                                 []string
	QuotaKey                                              string
	Headers                                               http.Header
	ProxyURL                                              *url.URL
	DisableProxy                                          bool
	DialContext                                           func(context.Context, string, string) (net.Conn, error)
	RoundTripper                                          http.RoundTripper
	Transport                                             Transport
	Settings                                              Settings
	SessionID                                             string
	SessionMaxConcurrentRequests                          int
	Logger                                                Logger
	LogLevel                                              *slog.Level
	Plugins                                               []QueryPlugin
	UnsafeIncludeStatement, UnsafeIncludeErrorDiagnostics bool
	DefaultHTTPFormat                                     string
	dsnAuth                                               bool
}

func LogLevelValue(level slog.Level) *slog.Level { return new(level) }

func validURLHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, "/\\@?#,[]") || strings.ContainsFunc(host, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return false
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(u.Host, "[") {
		return false
	}
	if strings.HasPrefix(u.Host, "[") {
		if ip, _, _ := strings.Cut(host, "%"); net.ParseIP(ip) == nil {
			return false
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0
	}
	return !strings.HasSuffix(u.Host, ":")
}

// ParseDSN parses connection options without retaining URL userinfo.
func ParseDSN(dsn string) (Config, error) {
	cfg, ok := parseDSN(dsn)
	if !ok {
		return Config{}, invalidConfig("invalid ClickHouse DSN")
	}
	return cfg, nil
}

func parseDSN(dsn string) (Config, bool) {
	var cfg Config
	if !utf8.ValidString(dsn) || strings.ContainsFunc(dsn, unicode.IsControl) || strings.Contains(dsn, "#") {
		return cfg, false
	}
	scheme, rest, ok := strings.Cut(dsn, "://")
	if !ok {
		return cfg, false
	}
	switch scheme {
	case "http", "https":
		cfg.Protocol = ProtocolHTTP
	case "clickhouse", "clickhouses":
		cfg.Protocol = ProtocolNative
	default:
		return cfg, false
	}
	cfg.TLS.Enabled = scheme == "https" || scheme == "clickhouses"
	end := strings.IndexAny(rest, "/?")
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	userinfo, hosts, hasUser := strings.CutLast(authority, "@")
	if !hasUser {
		hosts = authority
	} else if strings.Contains(userinfo, "@") {
		return cfg, false
	}
	for i, host := range strings.Split(hosts, ",") {
		auth := ""
		if hasUser {
			auth = userinfo + "@"
		}
		u, err := url.Parse(scheme + "://" + auth + host + tail)
		if err != nil || u.Opaque != "" || !validURLHost(u) || strings.ContainsFunc(u.Path, unicode.IsControl) {
			return Config{}, false
		}
		if i == 0 {
			cfg.Database = cmp.Or(strings.TrimPrefix(u.Path, "/"), "default")
			if cfg.Database != "default" && sqllex.ValidateIdentifier(cfg.Database) != nil {
				return Config{}, false
			}
			if u.User != nil {
				cfg.Auth.Username = u.User.Username()
				cfg.Auth.Password, _ = u.User.Password()
				cfg.dsnAuth = true
				if cfg.Auth.Username == "" || cfg.Auth.validate() != nil {
					return Config{}, false
				}
			}
			values, err := url.ParseQuery(u.RawQuery)
			if err != nil {
				return Config{}, false
			}
			cfg.Settings = make(Settings, len(values))
			for key, vals := range values {
				if len(vals) != 1 || strings.ContainsFunc(vals[0], unicode.IsControl) || !utf8.ValidString(vals[0]) {
					return Config{}, false
				}
				cfg.Settings[key] = vals[0]
			}
			if len(cfg.Settings) == 0 {
				cfg.Settings = nil
			} else if err := ValidateSettings(cfg.Settings); err != nil {
				return Config{}, false
			}
		}
		if cfg.Protocol == ProtocolNative {
			port := u.Port()
			if cfg.TLS.Enabled {
				port = cmp.Or(port, "9440")
			}
			cfg.Addrs = append(cfg.Addrs, net.JoinHostPort(u.Hostname(), cmp.Or(port, "9000")))
			continue
		}
		u.User, u.Path, u.RawPath, u.RawQuery, u.ForceQuery = nil, "/", "", "", false
		cfg.Endpoints = append(cfg.Endpoints, u.String())
	}
	return cfg, true
}
