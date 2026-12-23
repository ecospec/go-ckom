package httpch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/internal/errcodes"
)

type Kind string

const (
	KindClientValidation Kind = "client_validation"
	KindSession          Kind = "session"
	KindInternal         Kind = "internal"
	KindDecode           Kind = "decode"
	KindRequestFailed    Kind = "request_failed"
	KindTimeout          Kind = "timeout"
	KindAborted          Kind = "aborted"
)

type ExecutionState string

const (
	StateNotSent  ExecutionState = "not_sent"
	StateRejected ExecutionState = "rejected"
	StateUnknown  ExecutionState = "unknown"
)

const maxErrorBody = 512 << 10

type Error struct {
	Kind                         Kind
	ExecutionState               ExecutionState
	Message, QueryID, SessionID  string
	HTTPStatus, ClickHouseCode   int
	ClickHouseName, ResponseText string
	RequestTimeout               time.Duration
	Cause                        error
}

func (e *Error) Error() string {
	if e.ClickHouseCode != 0 {
		name, _ := errcodes.LookupClickHouseError(e.ClickHouseCode)
		if name = cmp.Or(name, e.ClickHouseName); name != "" {
			return fmt.Sprintf("httpch: ClickHouse error %d (%s)", e.ClickHouseCode, name)
		}
		return fmt.Sprintf("httpch: ClickHouse error %d", e.ClickHouseCode)
	}
	if e.ClickHouseName != "" {
		if e.HTTPStatus != 0 {
			return fmt.Sprintf("httpch: %s (HTTP %d)", e.ClickHouseName, e.HTTPStatus)
		}
		return "httpch: " + e.ClickHouseName
	}
	if e.Kind == KindRequestFailed && e.HTTPStatus != 0 {
		return fmt.Sprintf("httpch: request failed (HTTP %d)", e.HTTPStatus)
	}
	return "httpch: " + cmp.Or(e.Message, string(e.Kind), "error")
}

func (e *Error) Unwrap() error { return e.Cause }

type ResponseMeta struct {
	HTTPStatus                int
	QueryID, SessionID        string
	RequestTimeout            time.Duration
	Format, Timezone, Summary string
	Headers                   http.Header
}

func (m ResponseMeta) err(kind Kind, state ExecutionState, message string, cause error) *Error {
	// URL errors can embed credentials, query values, or the full malformed URL.
	if _, unsafe := errors.AsType[*url.Error](cause); unsafe {
		cause = nil
	}
	return &Error{
		Kind: kind, ExecutionState: state, Message: message, Cause: cause,
		QueryID: m.QueryID, SessionID: m.SessionID, HTTPStatus: m.HTTPStatus, RequestTimeout: m.RequestTimeout,
	}
}

func validation(message string) *Error {
	return (ResponseMeta{}).err(KindClientValidation, StateNotSent, message, nil)
}

func exchangeError(ctx context.Context, meta ResponseMeta, state ExecutionState, cause error) *Error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded):
		return meta.err(KindTimeout, state, "request timed out", cmp.Or(context.Cause(ctx), cause))
	case errors.Is(ctx.Err(), context.Canceled) || errors.Is(cause, context.Canceled):
		return meta.err(KindAborted, state, "request canceled", cmp.Or(context.Cause(ctx), cause))
	}
	if ne, ok := errors.AsType[net.Error](cause); ok && ne.Timeout() {
		return meta.err(KindTimeout, state, "request timed out", cause)
	}
	return meta.err(KindRequestFailed, state, "request exchange failed", cause)
}

var (
	bodyCode = regexp.MustCompile(`\bCode:[ \t]*([0-9]+)\.[ \t]*DB::[A-Za-z]`)
	bodyName = regexp.MustCompile(`\(([A-Z][A-Z0-9_]+)\)`)
)

func isExceptionName(s string) bool {
	if len(s) == 0 || len(s) > 128 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if c := s[i]; (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func (m ResponseMeta) serverError(text string, cause error) *Error {
	text = strings.TrimSpace(text[:min(len(text), maxErrorBody)])
	code := exceptionCode(m.Headers.Get("X-Clickhouse-Exception-Code"))
	if code <= 0 {
		if match := bodyCode.FindStringSubmatch(text); match != nil {
			code = exceptionCode(match[1])
		}
	}
	name, known := "", false
	if code != 0 {
		name, known = errcodes.LookupClickHouseError(code)
	}
	if !known && !credentialRejection(m.HTTPStatus, name) {
		if name = m.Headers.Get("X-Clickhouse-Exception-Name"); !isExceptionName(name) {
			name = ""
			if bodyCode.MatchString(text) {
				for rest := text; ; {
					match := bodyName.FindStringSubmatchIndex(rest)
					if match == nil {
						break
					}
					cand := rest[match[2]:match[3]]
					name, rest = cand[:min(len(cand), 128)], rest[match[1]:]
				}
			}
		}
	}
	if credentialRejection(m.HTTPStatus, name) {
		e := m.err(KindRequestFailed, StateRejected, "ClickHouse authentication failed", nil)
		e.ClickHouseCode, e.ClickHouseName = code, name
		return e
	}
	msg := ""
	if code == 0 && name == "" {
		msg = "ClickHouse rejected the request"
	}
	e := m.err(KindRequestFailed, StateRejected, msg, cause)
	e.ClickHouseCode, e.ClickHouseName, e.ResponseText = code, name, text
	return e
}

func exceptionCode(s string) int {
	if code, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && code > 0 {
		return code
	}
	return 0
}

func credentialRejection(status int, name string) bool {
	return status == http.StatusUnauthorized || status == http.StatusProxyAuthRequired ||
		name == "AUTHENTICATION_FAILED" || name == "WRONG_PASSWORD" || name == "REQUIRED_PASSWORD" || name == "UNKNOWN_USER"
}
