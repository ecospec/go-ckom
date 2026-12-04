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

	"github.com/MunMunMiao/go-ckom/internal/errcodes"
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
	Kind           Kind
	ExecutionState ExecutionState
	Message        string
	QueryID        string
	SessionID      string
	HTTPStatus     int
	ClickHouseCode int
	ClickHouseName string
	ResponseText   string
	RequestTimeout time.Duration
	Cause          error
}

func (e *Error) Error() string {
	if e.ClickHouseCode != 0 {
		name, _ := errcodes.LookupClickHouseError(e.ClickHouseCode)
		if name := cmp.Or(name, e.ClickHouseName); name != "" {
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
	HTTPStatus     int
	QueryID        string
	SessionID      string
	RequestTimeout time.Duration
	Format         string
	Timezone       string
	Summary        string
	Headers        http.Header
}

func (m ResponseMeta) err(kind Kind, state ExecutionState, message string, cause error) *Error {
	// URL errors can embed credentials, query values, or the full malformed URL.
	if _, unsafe := errors.AsType[*url.Error](cause); unsafe {
		cause = nil
	}
	return &Error{
		Kind: kind, ExecutionState: state, Message: message, Cause: cause,
		QueryID: m.QueryID, SessionID: m.SessionID, HTTPStatus: m.HTTPStatus,
		RequestTimeout: m.RequestTimeout,
	}
}

func validation(message string) *Error {
	return (ResponseMeta{}).err(KindClientValidation, StateNotSent, message, nil)
}

func exchangeError(ctx context.Context, meta ResponseMeta, state ExecutionState, cause error) *Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
		return meta.err(KindTimeout, state, "request timed out", cmp.Or(context.Cause(ctx), cause))
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(cause, context.Canceled) {
		return meta.err(KindAborted, state, "request canceled", cmp.Or(context.Cause(ctx), cause))
	}
	if ne, ok := errors.AsType[net.Error](cause); ok && ne.Timeout() {
		return meta.err(KindTimeout, state, "request timed out", cause)
	}
	return meta.err(KindRequestFailed, state, "request exchange failed", cause)
}

var (
	bodyCode      = regexp.MustCompile(`\bCode:[ \t]*([0-9]+)\.[ \t]*DB::[A-Za-z]`)
	bodyName      = regexp.MustCompile(`\(([A-Z][A-Z0-9_]+)\)`)
	exceptionName = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
	legacyMarker  = regexp.MustCompile(`(?m)^[ \t]*__exception__[ \t]*\r?$`)
	legacyCode    = regexp.MustCompile(`(?m)^[ \t]*Code:[ \t]*[0-9]+\.[ \t]*DB::[A-Za-z]`)
)

func (m ResponseMeta) serverError(text string, cause error) *Error {
	text = strings.TrimSpace(text[:min(len(text), maxErrorBody)])
	code := exceptionCode(m.Headers.Get("X-ClickHouse-Exception-Code"))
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
		name = m.Headers.Get("X-ClickHouse-Exception-Name")
		if len(name) > 128 || !exceptionName.MatchString(name) {
			name = ""
			if bodyCode.MatchString(text) {
				for rest := text; ; {
					match := bodyName.FindStringSubmatchIndex(rest)
					if match == nil {
						break
					}
					candidate := rest[match[2]:match[3]]
					name = candidate[:min(len(candidate), 128)]
					rest = rest[match[1]:]
				}
			}
		}
	}
	if credentialRejection(m.HTTPStatus, name) {
		e := m.err(KindRequestFailed, StateRejected, "ClickHouse authentication failed", nil)
		e.ClickHouseCode, e.ClickHouseName = code, name
		return e
	}
	var message string
	if code == 0 && name == "" {
		message = "ClickHouse rejected the request"
	}
	e := m.err(KindRequestFailed, StateRejected, message, cause)
	e.ClickHouseCode, e.ClickHouseName, e.ResponseText = code, name, text
	return e
}

func exceptionCode(s string) int {
	code, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || code < 0 {
		return 0
	}
	return code
}

func credentialRejection(status int, name string) bool {
	switch name {
	case "AUTHENTICATION_FAILED", "WRONG_PASSWORD", "REQUIRED_PASSWORD", "UNKNOWN_USER":
		return true
	}
	return status == http.StatusUnauthorized || status == http.StatusProxyAuthRequired
}
