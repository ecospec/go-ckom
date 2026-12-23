package httpch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type Settings map[string]any

type RequestOptions struct {
	Headers                  http.Header
	Settings, ForcedSettings Settings
	SessionID, ReplicaTag    string
	SessionCheck             bool
	SessionTimeout           int
	DisableSession           bool
	QueryID, Database        string
	Roles                    []string
	QuotaKey                 string
	TraceContext             TraceContext
	RequestTimeout           time.Duration
}

type TraceContext struct{ TraceParent, TraceState string }
type Param struct {
	Type  chtype.TypeDesc
	Value any
}
type ExternalTable struct {
	Name, Structure, Format string
	Data                    []byte
}
type QueryRequest struct {
	RequestOptions
	SQL            string
	ValidatedSQL   bool
	Params         map[string]Param
	RawParams      map[string]string
	ExternalTables []ExternalTable
}
type InsertRequest struct{ QueryRequest }
type CommandRequest struct {
	QueryRequest
	Format string
}
type EndpointRequest struct {
	RequestOptions
	Method, Path string
}

type requestPlan struct {
	method                          string
	path                            *url.URL
	headers                         http.Header
	query                           url.Values
	useTLS, legacyOnEOF             bool
	payload                         string
	payloadBytes                    []byte
	payloadBuf                      *bytes.Buffer
	produce                         func(context.Context, io.Writer) error
	meta                            ResponseMeta
	timeout                         time.Duration
	compression, requestCompression Compression
}

func (p *requestPlan) releasePayload() {
	if p.payloadBuf != nil {
		pool.PutBuffer(p.payloadBuf)
		p.payloadBuf, p.payloadBytes = nil, nil
	}
}

func compressPayload(ctx context.Context, p *requestPlan, data []byte) error {
	buf := pool.Buffer()
	w := compressionWriter(buf, p.requestCompression)
	_, writeErr := w.Write(data)
	if err := cmp.Or(writeErr, w.Close()); err != nil {
		pool.PutBuffer(buf)
		return exchangeError(ctx, p.meta, StateNotSent, err)
	}
	p.payload, p.payloadBuf, p.payloadBytes = "", buf, buf.Bytes()
	return nil
}

func validTraceParent(s string) bool {
	if len(s) != 55 || s[0] != '0' || s[1] != '0' || s[2] != '-' || s[35] != '-' || s[52] != '-' {
		return false
	}
	isHex := func(b byte) bool { return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') }
	var traceNZ, spanNZ bool
	for i := 3; i < 35; i++ {
		if !isHex(s[i]) {
			return false
		}
		traceNZ = traceNZ || s[i] != '0'
	}
	for i := 36; i < 52; i++ {
		if !isHex(s[i]) {
			return false
		}
		spanNZ = spanNZ || s[i] != '0'
	}
	return traceNZ && spanNZ && isHex(s[53]) && isHex(s[54])
}

func headerValueOK(s string) bool {
	for i := range len(s) {
		if s[i] < ' ' && s[i] != '\t' || s[i] == 127 {
			return false
		}
	}
	return utf8.ValidString(s)
}

func validateRequestMetadata(application, quotaKey string, roles []string) error {
	if !sqllex.ValidPlainText(application) || !sqllex.ValidPlainText(quotaKey) {
		return validation("invalid application name or quota key")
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
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("!#$%&'*+-.^`_|~", rune(c)) {
			return false
		}
	}
	return true
}

func mergeHeaders(layers ...http.Header) (http.Header, error) {
	return mergeHeaderLayers(false, layers)
}

// MergeRequestHeaders validates header layers before they reach a transport.
func MergeRequestHeaders(layers ...http.Header) (http.Header, error) {
	return mergeHeaderLayers(true, layers)
}

func mergeHeaderLayers(strict bool, layers []http.Header) (http.Header, error) {
	out := make(http.Header)
	for _, h := range layers {
		if len(h) == 0 {
			continue
		}
		var seen map[string]bool
		if strict {
			seen = make(map[string]bool, len(h))
		}
		for _, name := range slices.Sorted(maps.Keys(h)) {
			values := h[name]
			if !headerNameOK(name) || slices.ContainsFunc(values, func(v string) bool { return !headerValueOK(v) }) {
				return nil, validation("invalid HTTP header")
			}
			key := http.CanonicalHeaderKey(name)
			if strict {
				if seen[key] {
					return nil, validation("invalid HTTP header")
				}
				seen[key] = true
			} else if name != key {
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

func validBearer(token string) bool {
	return token != "" && headerValueOK(token) && !strings.ContainsAny(token, " \t")
}

func (t *Transport) effectiveAuthMode() AuthMode {
	if t.authMode != AuthAuto {
		return t.authMode
	}
	if t.jwtProvider != nil || t.bearerToken != "" {
		return AuthBearer
	}
	if t.username != "" || t.password != "" {
		return AuthBasic
	}
	return AuthAuto
}

func (t *Transport) validateAuth() error {
	mode := t.effectiveAuthMode()
	if mode > AuthMTLS || !headerValueOK(t.username) || !headerValueOK(t.password) ||
		mode == AuthBasic && strings.Contains(t.username, ":") ||
		mode == AuthBearer && (t.jwtProvider == nil && !validBearer(t.bearerToken) || t.jwtProvider != nil && t.bearerToken != "") {
		return validation("invalid ClickHouse credentials")
	}
	if mode == AuthMTLS && t.cfg.TLSConfig == nil {
		for _, ep := range t.endpoints {
			if ep.Scheme != "https" {
				return validation("certificate authentication requires TLS")
			}
		}
	}
	return nil
}

func (t *Transport) setAuth(ctx context.Context, p *requestPlan) error {
	h := p.headers
	delete(h, certHeader)
	mode := t.effectiveAuthMode()
	if mode == AuthAuto {
		return nil
	}
	delete(h, "Authorization")
	delete(h, userHeader)
	delete(h, keyHeader)
	username := cmp.Or(t.username, "default")
	switch mode {
	case AuthBasic:
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+t.password)))
	case AuthHeaders:
		h.Set(userHeader, username)
		h.Set(keyHeader, t.password)
	case AuthBearer:
		token := t.bearerToken
		if t.jwtProvider != nil {
			val, err := t.jwtProvider(ctx)
			if err != nil || !validBearer(val) {
				if ctx.Err() != nil {
					return exchangeError(ctx, p.meta, StateNotSent, ctx.Err())
				}
				return validation("ClickHouse JWT provider returned invalid credentials")
			}
			token = val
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

func (t *Transport) prepare(ctx context.Context, opts RequestOptions, statement bool) (*requestPlan, error) {
	roles := opts.Roles
	if statement && roles == nil {
		roles = t.cfg.Roles
	}
	if roles != nil && len(roles) == 0 {
		return nil, validation(EmptyRoleSetMessage)
	}
	if err := validateRequestMetadata(t.cfg.Application, opts.QuotaKey, opts.Roles); err != nil {
		return nil, err
	}
	timeout := cmp.Or(opts.RequestTimeout, t.cfg.RequestTimeout)
	if timeout < 0 {
		return nil, validation("invalid request options")
	}
	if opts.QueryID != "" && sqllex.ValidateQueryID(opts.QueryID) != nil {
		return nil, validation("invalid query ID")
	}
	if opts.QueryID == "" && statement {
		opts.QueryID = uuid.NewV4().String()
	}
	p := &requestPlan{
		method: http.MethodPost, query: make(url.Values),
		compression: t.cfg.Compression, requestCompression: t.cfg.RequestCompression,
		timeout: timeout, meta: ResponseMeta{QueryID: opts.QueryID, RequestTimeout: timeout},
	}
	if opts.QueryID != "" {
		p.query.Set("query_id", opts.QueryID)
	}
	if statement {
		for _, role := range roles {
			p.query.Add("role", role)
		}
		if err := t.applySession(p, opts); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, exchangeError(ctx, p.meta, StateNotSent, err)
	}
	if len(opts.Headers) == 0 {
		p.headers = t.baseHeaders.Clone()
	} else {
		h, err := mergeHeaders(http.Header{"User-Agent": {cmp.Or(t.cfg.Application, "go-ckom")}}, t.cfg.Headers, opts.Headers)
		if err != nil {
			return nil, err
		}
		for _, k := range []string{"Content-Type", "Content-Encoding", "Accept-Encoding"} {
			h.Del(k)
		}
		p.headers = h
	}
	if opts.ReplicaTag != "" {
		if !headerValueOK(opts.ReplicaTag) {
			return nil, validation("invalid replica tag")
		}
		p.headers.Set(tagHeader, opts.ReplicaTag)
	}
	if opts.TraceContext.TraceParent != "" {
		p.headers.Set("Traceparent", opts.TraceContext.TraceParent)
	}
	if opts.TraceContext.TraceState != "" {
		if !headerValueOK(opts.TraceContext.TraceState) {
			return nil, validation("invalid tracestate")
		}
		p.headers.Set("Tracestate", opts.TraceContext.TraceState)
	}
	if v, set := p.headers["Traceparent"]; set && (len(v) != 1 || !validTraceParent(v[0])) {
		return nil, validation("invalid traceparent")
	}
	if err := t.setAuth(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (t *Transport) applySession(p *requestPlan, opts RequestOptions) error {
	id, check, timeout := cmp.Or(opts.SessionID, t.cfg.SessionID), opts.SessionCheck, opts.SessionTimeout
	if opts.DisableSession {
		id, timeout = "", 0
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

func mergeSettingsInto(out Settings, layers ...Settings) error {
	for _, settings := range layers {
		for _, key := range slices.Sorted(maps.Keys(settings)) {
			name := strings.ToLower(key)
			if sqllex.ReservedSettingKey(name) {
				return validation("reserved ClickHouse setting")
			}
			switch name {
			case "async_insert", "wait_for_async_insert", "enable_http_compression", "wait_end_of_query",
				"http_wait_end_of_query", "http_write_exception_in_output_format", "output_format_json_quote_64bit_integers",
				"output_format_json_quote_decimals", "date_time_output_format", "network_compression_method", "compress", "decompress", "quota_key", "client_protocol_version":
			default:
				name = key
			}
			if sqllex.ValidateIdentifier(key) != nil {
				return validation("invalid ClickHouse setting name")
			}
			text, ok := sqllex.SettingText(settings[key], false)
			if !ok || !sqllex.ValidPlainText(text) {
				return validation("invalid ClickHouse setting value")
			}
			out[name] = text
		}
	}
	return nil
}

func settingFlag(settings Settings, key string) (bool, bool) {
	if value, ok := settings[key].(string); ok {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "0", "-0", "false":
			return false, true
		case "1", "true":
			return true, true
		}
	}
	return false, false
}

func (t *Transport) statementSettings(p *requestPlan, opts RequestOptions, streaming, eager bool) error {
	if len(t.baseSettings) == 0 && len(opts.Settings) == 0 && len(opts.ForcedSettings) == 0 {
		if p.compression == CompressionGzip || p.compression == CompressionDeflate {
			p.query.Set("enable_http_compression", "1")
		} else if p.compression == CompressionNone && streaming {
			p.query.Set("enable_http_compression", "0")
		}
		if eager {
			p.query.Set("wait_end_of_query", "1")
		}
	} else {
		settings := make(Settings, len(t.baseSettings)+len(opts.Settings)+len(opts.ForcedSettings)+2)
		maps.Copy(settings, t.baseSettings)
		if err := mergeSettingsInto(settings, opts.Settings, opts.ForcedSettings); err != nil {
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
		for k, v := range settings {
			p.query.Set(k, v.(string))
		}
	}
	p.query.Set("http_write_exception_in_output_format", "0")
	p.query.Set("output_format_json_quote_64bit_integers", "1")
	p.query.Set("output_format_json_quote_decimals", "1")
	p.query.Set("date_time_output_format", "iso")
	if db := cmp.Or(opts.Database, t.cfg.Database); db != "" &&
		(db != "default" || opts.Database == "default" && t.cfg.Database != "" && t.cfg.Database != "default") {
		p.query.Set("database", db)
	}
	if quota := cmp.Or(opts.QuotaKey, t.cfg.QuotaKey); quota != "" {
		p.query.Set("quota_key", quota)
	}
	return nil
}

func queryParams(req QueryRequest) (url.Values, error) {
	if len(req.RawParams) == 0 && len(req.Params) == 0 {
		return nil, nil
	}
	params := make(url.Values, len(req.RawParams)+len(req.Params))
	for k, v := range req.RawParams {
		if strings.HasPrefix(strings.ToLower(k), "orm_param") || sqllex.ValidateQueryParamKey(k) != nil {
			return nil, validation("invalid or reserved raw parameter name")
		}
		params.Set("param_"+k, v)
	}
	for k, p := range req.Params {
		if sqllex.ValidateQueryParamKey(k) != nil {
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
		params.Set("param_"+k, text)
	}
	return params, nil
}

func statementSQL(stmt, format string, validated bool) (string, error) {
	sql := stmt
	if !validated {
		var err error
		if sql, err = sqllex.ValidateSingleStatement(stmt); err != nil {
			return "", validation("invalid SQL statement")
		}
	}
	if format == "" {
		return sql, nil
	}
	if sqllex.ValidateIdentifier(format) != nil {
		return "", validation("invalid ClickHouse format")
	}
	if existing, ok := sqllex.TrailingFormat(sql); ok {
		if !strings.EqualFold(existing, format) {
			return "", validation("SQL FORMAT conflicts with the requested format")
		}
		return sql, nil
	}
	return sql + "\nFORMAT " + format, nil
}

func (t *Transport) statement(ctx context.Context, req QueryRequest, format string, streaming, eager, data bool) (*requestPlan, error) {
	sql, err := statementSQL(req.SQL, format, req.ValidatedSQL)
	if err != nil {
		return nil, err
	}
	if len(req.ExternalTables) > 0 {
		if data {
			return nil, validation("HTTP external tables cannot be combined with a streaming request body")
		}
		seen := make(map[string]bool, len(req.ExternalTables))
		for _, ext := range req.ExternalTables {
			if sqllex.ValidateIdentifier(ext.Name) != nil || seen[ext.Name] ||
				strings.TrimSpace(ext.Structure) == "" || !sqllex.ValidPlainText(ext.Structure) ||
				ext.Format != "" && sqllex.ValidateIdentifier(ext.Format) != nil {
				return nil, validation("invalid external table definition")
			}
			seen[ext.Name] = true
		}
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
	// ClickHouse HTTP cannot decompress multipart/form-data bodies via Content-Encoding / decompress=1.
	isMultipart := !data && (len(params) > 0 || len(req.ExternalTables) > 0)
	p.applyCompression(!isMultipart)
	switch {
	case data:
		p.query.Set("query", sql)
		maps.Copy(p.query, params)
	case !isMultipart:
		p.headers.Set("Content-Type", "text/plain; charset=utf-8")
		p.payload = sql
		if p.payload != "" && p.requestCompression != CompressionNone {
			if err := compressPayload(ctx, p, []byte(p.payload)); err != nil {
				return nil, err
			}
		}
	default:
		if err := buildMultipart(p, sql, params, req.ExternalTables); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func buildMultipart(p *requestPlan, sql string, params url.Values, tables []ExternalTable) error {
	buf := pool.Buffer()
	mw := multipart.NewWriter(buf)
	err := mw.WriteField("query", sql)
	for _, k := range slices.Sorted(maps.Keys(params)) {
		if err == nil {
			err = mw.WriteField(k, params.Get(k))
		}
	}
	for _, ext := range tables {
		if err != nil {
			break
		}
		p.query.Set(ext.Name+"_structure", ext.Structure)
		if ext.Format != "" {
			p.query.Set(ext.Name+"_format", ext.Format)
		}
		if part, cerr := mw.CreateFormFile(ext.Name, ext.Name); cerr != nil {
			err = cerr
		} else {
			_, err = part.Write(ext.Data)
		}
	}
	if err = cmp.Or(err, mw.Close()); err != nil {
		pool.PutBuffer(buf)
		return err
	}
	p.headers.Set("Content-Type", mw.FormDataContentType())
	p.payloadBuf, p.payloadBytes = buf, buf.Bytes()
	return nil
}

func (p *requestPlan) applyCompression(body bool) {
	p.query.Del("compress")
	p.query.Del("decompress")
	if enc := httpEncoding(p.compression); enc != "" {
		p.headers.Set("Accept-Encoding", enc)
	} else if p.compression == CompressionLZ4 {
		p.query.Set("compress", "1")
		if !p.query.Has("network_compression_method") {
			p.query.Set("network_compression_method", "LZ4")
		}
	}
	if !body {
		return
	}
	if enc := httpEncoding(p.requestCompression); enc != "" {
		p.headers.Set("Content-Encoding", enc)
	} else if p.requestCompression == CompressionLZ4 {
		p.query.Set("decompress", "1")
	}
}

func httpEncoding(c Compression) string {
	return [4]string{"", "gzip", "deflate", ""}[c]
}

func endpointPath(raw string) (*url.URL, error) {
	p, err := url.Parse(raw)
	if err != nil || p.IsAbs() || p.Opaque != "" || p.Host != "" || p.User != nil || strings.HasPrefix(raw, "//") ||
		p.ForceQuery || p.RawQuery != "" || p.Fragment != "" || strings.ContainsAny(p.Path, "\\?#\r\n\x00") {
		return nil, validation("invalid relative endpoint path")
	}
	for seg := range strings.SplitSeq(p.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, validation("invalid relative endpoint path")
		}
	}
	return p, nil
}

var errMissingResponse = errors.New("round tripper returned no response")
