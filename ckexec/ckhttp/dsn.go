package ckhttp

import (
	"cmp"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

// ParseDSN parses an http:// or https:// DSN (supporting comma-separated multi-host
// endpoints, userinfo, /database, and ?setting=val query parameters).
func ParseDSN(dsn string) (Config, error) {
	cfg, ok := parseDSN(dsn)
	if !ok {
		return Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid ClickHouse HTTP DSN", nil)
	}
	return cfg, nil
}

func parseDSN(dsn string) (Config, bool) {
	var cfg Config
	if !utf8.ValidString(dsn) || strings.ContainsFunc(dsn, unicode.IsControl) || strings.Contains(dsn, "#") {
		return cfg, false
	}
	scheme, rest, ok := strings.Cut(dsn, "://")
	if !ok || (scheme != "http" && scheme != "https") {
		return cfg, false
	}
	cfg.TLS.Enabled = scheme == "https"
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
				if cfg.Auth.Username == "" || validateAuth(cfg.Auth) != nil {
					return Config{}, false
				}
			}
			values, err := url.ParseQuery(u.RawQuery)
			if err != nil {
				return Config{}, false
			}
			for key, vals := range values {
				if len(vals) != 1 || strings.ContainsFunc(vals[0], unicode.IsControl) || !utf8.ValidString(vals[0]) {
					return Config{}, false
				}
				cfg.Settings = append(cfg.Settings, query.Setting(key, vals[0]))
			}
			if err := query.ValidateSettings(cfg.Settings); err != nil {
				return Config{}, false
			}
		}
		u.User, u.Path, u.RawPath, u.RawQuery, u.ForceQuery = nil, "/", "", "", false
		cfg.Endpoints = append(cfg.Endpoints, u.String())
	}
	return cfg, len(cfg.Endpoints) > 0
}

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
