package httpch

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type Settings map[string]any

type SessionOptions struct {
	ID         string
	Check      bool
	Timeout    int // Seconds.
	ReplicaTag string
	Headers    http.Header
	Settings   Settings
}

type RequestOptions struct {
	Headers            http.Header
	PluginHeaders      http.Header
	Settings           Settings
	ForcedSettings     Settings
	Session            SessionOptions
	SessionID          string
	SessionCheck       bool
	SessionTimeout     int // Seconds.
	DisableSession     bool
	ReplicaTag         string
	QueryID            string
	Database           string
	Roles              []string
	QuotaKey           string
	AuthOverride       *Auth
	TraceContext       TraceContext
	Compression        *Compression // Response compression override.
	RequestCompression *Compression
	RequestTimeout     time.Duration
}

type TraceContext struct {
	TraceParent string
	TraceState  string
}

type Param struct {
	Type  chtype.TypeDesc
	Value any
}

type QueryRequest struct {
	RequestOptions
	SQL            string
	Params         map[string]Param
	RawParams      map[string]string
	InternalParams map[string]Param
}

type InsertRequest struct {
	QueryRequest
	Table   string
	Columns []string
}

type CommandRequest struct {
	QueryRequest
	Format      string
	Body        io.Reader
	ContentType string
}

type EndpointRequest struct {
	RequestOptions
	Method      string
	Path        string
	Body        io.Reader
	ContentType string
}

type requestPlan struct {
	method             string
	path               *url.URL
	headers            http.Header
	query              url.Values
	useTLS             bool
	payload            string
	produce            func(context.Context, io.Writer) error
	source             io.Closer
	legacyOnEOF        bool
	meta               ResponseMeta
	timeout            time.Duration
	compression        Compression
	requestCompression Compression
}

var traceParent = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

func headerValueOK(s string) bool {
	for i := range len(s) {
		if s[i] < ' ' && s[i] != '\t' || s[i] == 127 {
			return false
		}
	}
	return utf8.ValidString(s)
}

func metadataTextOK(s string) bool {
	return headerValueOK(s) && !strings.ContainsRune(s, '\t')
}

func validateRequestMetadata(application, quotaKey string, roles []string) error {
	if !metadataTextOK(application) {
		return validation("invalid application name")
	}
	if !metadataTextOK(quotaKey) {
		return validation("invalid quota key")
	}
	for _, role := range roles {
		if sqllex.ValidateIdentifier(role) != nil {
			return validation("invalid ClickHouse role")
		}
	}
	return nil
}

func headerNameOK(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^`_|~", rune(c))) {
			return false
		}
	}
	return true
}

func mergeHeaders(layers ...http.Header) (http.Header, error) {
	out := make(http.Header)
	for _, h := range layers {
		for _, name := range slices.Sorted(maps.Keys(h)) {
			values := h[name]
			if !headerNameOK(name) || slices.ContainsFunc(values, func(value string) bool { return !headerValueOK(value) }) {
				return nil, validation("invalid HTTP header")
			}
			key := http.CanonicalHeaderKey(name)
			if name != key {
				if _, canonical := h[key]; canonical {
					continue
				}
			}
			out[key] = slices.Clone(values)
		}
	}
	return out, nil
}

const (
	userHeader = "X-Clickhouse-User"
	keyHeader  = "X-Clickhouse-Key"
	certHeader = "X-Clickhouse-Ssl-Certificate-Auth"
	tagHeader  = "X-Clickhouse-Replica-Tag"
)

func (a Auth) mode() AuthMode {
	if a.Mode != AuthAuto {
		return a.Mode
	}
	switch {
	case a.JWTProvider != nil || a.BearerToken != "":
		return AuthBearer
	case a.Username != "" || a.Password != "":
		return AuthBasic
	default:
		return AuthAuto
	}
}

func (t *Transport) validateAuth(a Auth) error {
	mode := a.mode()
	if mode > AuthMTLS || !utf8.ValidString(a.Username) || !utf8.ValidString(a.Password) ||
		!headerValueOK(a.Username) || !headerValueOK(a.Password) ||
		mode == AuthBasic && strings.Contains(a.Username, ":") ||
		mode == AuthBearer && (a.JWTProvider == nil && !validBearer(a.BearerToken) || a.JWTProvider != nil && a.BearerToken != "") {
		return validation("invalid ClickHouse credentials")
	}
	if mode == AuthMTLS && t.cfg.TLSConfig == nil {
		for _, endpoint := range t.endpoints {
			if endpoint.Scheme != "https" {
				return validation("certificate authentication requires TLS")
			}
		}
	}
	return nil
}

func validBearer(token string) bool {
	return token != "" && headerValueOK(token) && !strings.ContainsAny(token, " \t")
}

func (t *Transport) setAuth(ctx context.Context, p *requestPlan, override *Auth) error {
	a := t.auth
	if override != nil {
		if t.dsnAuth {
			return validation("auth override is incompatible with database URL credentials")
		}
		a = *override
		if err := t.validateAuth(a); err != nil {
			return err
		}
	}

	h := p.headers
	delete(h, certHeader)
	mode := a.mode()
	if mode == AuthAuto {
		return nil
	}
	delete(h, "Authorization")
	delete(h, userHeader)
	delete(h, keyHeader)
	username := cmp.Or(a.Username, "default")
	switch mode {
	case AuthBasic:
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+a.Password)))
	case AuthHeaders:
		h.Set(userHeader, username)
		h.Set(keyHeader, a.Password)
	case AuthBearer:
		token := a.BearerToken
		if a.JWTProvider != nil {
			value, err := a.JWTProvider(ctx)
			if err != nil || !validBearer(value) {
				if ctx.Err() != nil {
					return exchangeError(ctx, p.meta, StateNotSent, ctx.Err())
				}
				return validation("ClickHouse JWT provider returned invalid credentials")
			}
			token = value
		}
		h.Set("Authorization", "Bearer "+token)
	case AuthMTLS:
		p.useTLS = true
		h.Set(certHeader, "on")
		h.Set(userHeader, username)
	}
	return nil
}

const EmptyRoleSetMessage = "HTTP transport cannot enforce an empty role set (SET ROLE NONE); specify explicit roles or use ProtocolNative"

func validateEffectiveRoles(opts RequestOptions, defaultRoles []string, statement bool) ([]string, error) {
	roles := opts.Roles
	if statement && roles == nil {
		roles = defaultRoles
	}
	if roles != nil && len(roles) == 0 {
		return nil, validation(EmptyRoleSetMessage)
	}
	return roles, nil
}

func (t *Transport) prepare(ctx context.Context, opts RequestOptions, statement bool) (*requestPlan, error) {
	if _, err := validateEffectiveRoles(opts, t.cfg.Roles, statement); err != nil {
		return nil, err
	}
	if err := validateRequestMetadata(t.cfg.Application, opts.QuotaKey, opts.Roles); err != nil {
		return nil, err
	}
	p := &requestPlan{
		method: http.MethodPost, query: make(url.Values), compression: t.cfg.Compression,
		requestCompression: t.cfg.RequestCompression,
		timeout:            cmp.Or(opts.RequestTimeout, t.cfg.RequestTimeout),
	}
	if opts.Compression != nil {
		p.compression = *opts.Compression
	}
	if opts.RequestCompression != nil {
		p.requestCompression = *opts.RequestCompression
	}
	if p.timeout < 0 || p.compression > CompressionLZ4 || p.requestCompression > CompressionLZ4 {
		return nil, validation("invalid request options")
	}
	p.meta.RequestTimeout = p.timeout
	if opts.QueryID != "" && sqllex.ValidateQueryID(opts.QueryID) != nil {
		return nil, validation("invalid query ID")
	}
	if opts.QueryID == "" && statement {
		opts.QueryID = uuid.NewV4().String()
	}
	p.meta.QueryID = opts.QueryID
	if opts.QueryID != "" {
		p.query.Set("query_id", opts.QueryID)
	}
	if statement {
		if err := t.applySession(p, opts); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, exchangeError(ctx, p.meta, StateNotSent, err)
	}

	defaults := http.Header{"User-Agent": {cmp.Or(t.cfg.Application, "go-ckom")}}
	h, err := mergeHeaders(defaults, t.cfg.PluginHeaders, opts.PluginHeaders, t.cfg.Headers,
		t.cfg.Session.Headers, opts.Session.Headers, opts.Headers)
	if err != nil {
		return nil, err
	}
	p.headers = h
	for _, key := range []string{"Content-Type", "Content-Encoding", "Accept-Encoding"} {
		h.Del(key)
	}
	if tag := cmp.Or(opts.ReplicaTag, opts.Session.ReplicaTag, t.cfg.Session.ReplicaTag); tag != "" {
		if !headerValueOK(tag) {
			return nil, validation("invalid replica tag")
		}
		h.Set(tagHeader, tag)
	}
	if err := setTrace(h, opts.TraceContext); err != nil {
		return nil, err
	}
	if err := t.setAuth(ctx, p, opts.AuthOverride); err != nil {
		return nil, err
	}
	return p, nil
}

func setTrace(h http.Header, trace TraceContext) error {
	if trace.TraceParent != "" {
		h.Set("Traceparent", trace.TraceParent)
	}
	if trace.TraceState != "" {
		if !headerValueOK(trace.TraceState) {
			return validation("invalid tracestate")
		}
		h.Set("Tracestate", trace.TraceState)
	}
	if values, set := h["Traceparent"]; set {
		if len(values) != 1 || !traceParent.MatchString(values[0]) ||
			values[0][3:35] == strings.Repeat("0", 32) || values[0][36:52] == strings.Repeat("0", 16) {
			return validation("invalid traceparent")
		}
	}
	return nil
}

func (t *Transport) applySession(p *requestPlan, opts RequestOptions) error {
	id := cmp.Or(opts.SessionID, opts.Session.ID, t.cfg.Session.ID)
	check := opts.SessionCheck || opts.Session.Check || t.cfg.Session.Check
	timeout := cmp.Or(opts.SessionTimeout, opts.Session.Timeout, t.cfg.Session.Timeout)
	if opts.DisableSession {
		id, check, timeout = "", opts.SessionCheck, 0
	}
	switch {
	case id != "" && sqllex.ValidateSessionID(id) != nil:
		return validation("invalid session ID")
	case check && id == "":
		return validation("session check requires a session ID")
	case timeout < 0:
		return validation("invalid session timeout")
	}
	p.meta.SessionID = id
	if id != "" {
		p.query.Set("session_id", id)
		if check {
			p.query.Set("session_check", "1")
		}
		if timeout > 0 {
			p.query.Set("session_timeout", strconv.Itoa(timeout))
		}
	}
	return nil
}

func mergeSettings(layers ...Settings) (Settings, error) {
	out := make(Settings)
	for _, settings := range layers {
		for _, key := range slices.Sorted(maps.Keys(settings)) {
			name := strings.ToLower(key)
			switch name {
			case "query", "query_id", "database", "session_id", "session_timeout", "session_check",
				"role", "default_format", "user", "username", "password":
				return nil, validation("reserved ClickHouse setting")
			case "async_insert", "wait_for_async_insert", "enable_http_compression", "wait_end_of_query",
				"http_wait_end_of_query", "http_write_exception_in_output_format", "output_format_json_quote_64bit_integers",
				"output_format_json_quote_decimals", "date_time_output_format", "network_compression_method", "compress", "decompress", "quota_key",
				"client_protocol_version":
			default:
				name = key
			}
			if strings.HasPrefix(strings.ToLower(key), "param_") {
				return nil, validation("reserved ClickHouse setting")
			}
			if sqllex.ValidateIdentifier(key) != nil {
				return nil, validation("invalid ClickHouse setting name")
			}
			text, ok := settingText(settings[key])
			if !ok {
				return nil, validation("invalid ClickHouse setting value")
			}
			out[name] = text
		}
	}
	return out, nil
}

func settingText(value any) (string, bool) {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		s := v.String()
		return s, metadataTextOK(s)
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
		return strconv.FormatFloat(v.Float(), 'g', -1, v.Type().Bits()), true
	default:
		return "", false
	}
}

func settingFlag(settings Settings, key string) (bool, bool) {
	value, ok := settings[key].(string)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "-0", "false":
		return false, true
	case "1", "true":
		return true, true
	default:
		return false, false
	}
}

func (t *Transport) statementSettings(p *requestPlan, opts RequestOptions, streaming, eager bool) error {
	roles, err := validateEffectiveRoles(opts, t.cfg.Roles, true)
	if err != nil {
		return err
	}
	settings, err := mergeSettings(t.cfg.Settings, t.cfg.Session.Settings, opts.Session.Settings, opts.Settings, opts.ForcedSettings)
	if err != nil {
		return err
	}
	if async, _ := settingFlag(settings, "async_insert"); async {
		if wait, set := settingFlag(settings, "wait_for_async_insert"); set && !wait {
			return validation("async_insert requires wait_for_async_insert")
		}
		settings["wait_for_async_insert"] = "1"
	}
	switch p.compression {
	case CompressionGzip, CompressionDeflate:
		if enabled, set := settingFlag(settings, "enable_http_compression"); set && !enabled {
			return validation("HTTP response compression is disabled by a setting")
		}
		settings["enable_http_compression"] = "1"
	case CompressionNone:
		if enabled, _ := settingFlag(settings, "enable_http_compression"); enabled {
			return validation("HTTP response compression requires gzip or deflate")
		}
		if _, set := settings["enable_http_compression"]; streaming && !set {
			settings["enable_http_compression"] = "0"
		}
	}
	if eager && settings["wait_end_of_query"] == nil && settings["http_wait_end_of_query"] == nil {
		settings["wait_end_of_query"] = "1"
	}
	settings["http_write_exception_in_output_format"] = "0"
	settings["output_format_json_quote_64bit_integers"] = "1"
	settings["output_format_json_quote_decimals"] = "1"
	settings["date_time_output_format"] = "iso"
	for key, value := range settings {
		p.query.Set(key, value.(string))
	}
	if db := cmp.Or(opts.Database, t.cfg.Database); db != "" &&
		(db != "default" || opts.Database == "default" && t.cfg.Database != "" && t.cfg.Database != "default") {
		p.query.Set("database", db)
	}
	for _, role := range roles {
		p.query.Add("role", role)
	}
	if quota := cmp.Or(opts.QuotaKey, t.cfg.QuotaKey); quota != "" {
		p.query.Set("quota_key", quota)
	}
	return nil
}

func queryParams(req QueryRequest) (url.Values, error) {
	params := make(url.Values, len(req.RawParams)+len(req.Params)+len(req.InternalParams))
	for key, value := range req.RawParams {
		if strings.HasPrefix(strings.ToLower(key), "orm_param") || sqllex.ValidateQueryParamKey(key) != nil {
			return nil, validation("invalid or reserved raw parameter name")
		}
		params.Set("param_"+key, value)
	}
	for _, layer := range []map[string]Param{req.Params, req.InternalParams} {
		for key, p := range layer {
			if sqllex.ValidateQueryParamKey(key) != nil {
				return nil, validation("invalid typed parameter name")
			}
			bound, err := chtype.RebindParameterType(p.Type, p.Value)
			if err != nil {
				return nil, validation("invalid typed parameter")
			}
			text, err := chtype.FormatHTTPParam(bound, p.Value)
			if err != nil {
				return nil, validation("invalid typed parameter")
			}
			params.Set("param_"+key, text)
		}
	}
	return params, nil
}

var trailingFormat = regexp.MustCompile("(?i)(?:^|[^a-z0-9_$])(FORMAT)( +[a-z_][a-z0-9_]*| *\"[a-z_][a-z0-9_]*\"| *`[a-z_][a-z0-9_]*`)$")

func statementSQL(stmt, format string) (string, error) {
	sql, err := sqllex.ValidateSingleStatement(stmt)
	if err != nil || strings.ContainsRune(stmt, 0) {
		return "", validation("invalid SQL statement")
	}
	if format == "" {
		return sql, nil
	}
	if sqllex.ValidateIdentifier(format) != nil {
		return "", validation("invalid ClickHouse format")
	}
	// RedactSQL exposes the significant tokens without inspecting strings or comments.
	code := sqllex.RedactSQL(sql, 0)
	if match := trailingFormat.FindStringSubmatchIndex(code); match != nil &&
		canPrecedeFormat(strings.TrimSpace(code[:match[2]])) {
		if !strings.EqualFold(strings.Trim(code[match[4]:match[5]], " \"`"), format) {
			return "", validation("SQL FORMAT conflicts with the requested format")
		}
		return sql, nil
	}
	return sql + "\nFORMAT " + format, nil
}

func canPrecedeFormat(code string) bool {
	switch lastSQLWord(code) {
	case "", "SELECT", "DISTINCT", "ALL", "FROM", "JOIN", "AS", "BY", "WHERE", "PREWHERE",
		"HAVING", "AND", "OR", "XOR", "NOT", "IN", "BETWEEN", "ON", "WHEN", "THEN", "ELSE",
		",", ".", "=", "+", "-", "/", "%", "<", ">", "|", "&", "^":
		return false
	case "*":
		switch lastSQLWord(strings.TrimSpace(code[:len(code)-1])) {
		case "SELECT", "DISTINCT", "ALL", ".", ",":
			return true
		}
		return false
	default:
		return true
	}
}

func lastSQLWord(code string) string {
	if code == "" {
		return ""
	}
	tail := code[len(code)-1]
	if strings.ContainsRune(",.=+-*/%<>|&^", rune(tail)) {
		return string(tail)
	}
	if _, last, ok := strings.CutLast(code, " "); ok {
		code = last
	}
	return strings.ToUpper(code)
}

func (t *Transport) statement(ctx context.Context, req QueryRequest, format string, streaming, eager, data bool) (*requestPlan, error) {
	sql, err := statementSQL(req.SQL, format)
	if err != nil {
		return nil, err
	}
	params, err := queryParams(req)
	if err != nil {
		return nil, err
	}
	p, err := t.prepare(ctx, req.RequestOptions, true)
	if err != nil {
		return nil, err
	}
	if err := t.statementSettings(p, req.RequestOptions, streaming, eager); err != nil {
		return nil, err
	}
	p.applyCompression(true)
	switch {
	case data:
		p.query.Set("query", sql)
		maps.Copy(p.query, params)
	case len(params) == 0:
		p.headers.Set("Content-Type", "text/plain; charset=utf-8")
		p.payload = sql
	default:
		buf := pool.Buffer()
		defer pool.PutBuffer(buf)
		mw := multipart.NewWriter(buf)
		if err := mw.WriteField("query", sql); err != nil {
			return nil, err
		}
		for _, key := range slices.Sorted(maps.Keys(params)) {
			if err := mw.WriteField(key, params.Get(key)); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		p.headers.Set("Content-Type", mw.FormDataContentType())
		p.payload = buf.String()
	}
	if p.payload != "" && p.requestCompression != CompressionNone {
		buf := pool.Buffer()
		defer pool.PutBuffer(buf)
		w := compressionWriter(buf, p.requestCompression)
		_, writeErr := io.WriteString(w, p.payload)
		if err := cmp.Or(writeErr, w.Close()); err != nil {
			return nil, exchangeError(ctx, p.meta, StateNotSent, err)
		}
		p.payload = buf.String()
	}
	return p, nil
}

func (p *requestPlan) applyCompression(body bool) {
	// These two URL flags control framing rather than ClickHouse settings.
	p.query.Del("compress")
	p.query.Del("decompress")
	switch p.compression {
	case CompressionGzip:
		p.headers.Set("Accept-Encoding", "gzip")
	case CompressionDeflate:
		p.headers.Set("Accept-Encoding", "deflate")
	case CompressionLZ4:
		p.query.Set("compress", "1")
		if !p.query.Has("network_compression_method") {
			p.query.Set("network_compression_method", "LZ4")
		}
	}
	if body {
		switch p.requestCompression {
		case CompressionGzip:
			p.headers.Set("Content-Encoding", "gzip")
		case CompressionDeflate:
			p.headers.Set("Content-Encoding", "deflate")
		case CompressionLZ4:
			p.query.Set("decompress", "1")
		}
	}
}

func validPath(path string) bool {
	if strings.ContainsAny(path, "\\?#\r\n\x00") {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func endpointPath(raw string) (*url.URL, error) {
	p, err := url.Parse(raw)
	if err != nil || p.IsAbs() || p.Opaque != "" || p.Host != "" || p.User != nil || strings.HasPrefix(raw, "//") ||
		p.ForceQuery || p.RawQuery != "" || p.Fragment != "" || !validPath(p.Path) {
		return nil, validation("invalid relative endpoint path")
	}
	return p, nil
}

func (p *requestPlan) dataBody(body io.Reader, contentType string) error {
	if !headerValueOK(contentType) {
		return validation("invalid body content type")
	}
	p.headers.Set("Content-Type", cmp.Or(contentType, "application/octet-stream"))
	if body == nil {
		return nil
	}
	p.source, _ = body.(io.Closer)
	p.produce = func(_ context.Context, w io.Writer) error {
		_, err := io.Copy(w, body)
		return err
	}
	return nil
}

var errMissingResponse = errors.New("round tripper returned no response")
