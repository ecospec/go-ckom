package otel

import (
	"cmp"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	ckom "github.com/MunMunMiao/go-ckom"
)

type failure ckom.SafeErrorClassification

func classify(end ckom.QueryEnd) failure {
	if end.Error == (ckom.SafeErrorClassification{}) && end.ErrorKind == "" && end.ExecutionState == "" {
		safe := ckom.SafeErrorClassification{ErrorType: "Error"}
		isolate(func() { safe = ckom.ClassifyError(end.UnsafeErr) })
		return failure(safe)
	}
	// The client supplies numbers and classifications, but public callers can construct QueryEnd.
	kind := cmp.Or(ckom.ErrorKind(end.Error.Kind), end.ErrorKind)
	state := cmp.Or(ckom.ExecutionState(end.Error.ExecutionState), end.ExecutionState)
	safe := ckom.ClassifyError(&ckom.Error{
		Kind: kind, ExecutionState: state,
		ClickHouseCode: end.Error.ClickHouseCode, HTTPStatus: end.Error.HTTPStatus,
	})
	if kind == "" {
		safe.Kind = ""
		if safe.ClickHouseCode == 0 {
			safe.ErrorType = "Error"
		}
	}
	if state == "" {
		safe.ExecutionState = ""
	}
	return failure(safe)
}

func (f failure) attributes() []Attribute {
	if f.ErrorType == "" {
		return nil
	}
	attrs := []Attribute{StringAttr("error.type", f.ErrorType)}
	attrs = appendStrings(attrs, f.Kind, "ckom.error.kind")
	attrs = appendStrings(attrs, f.ExecutionState, "ckom.execution_state")
	return appendStrings(attrs, f.StatusCode, "db.response.status_code")
}

const credentialValue = `(?:"(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)|[^\s"'&,;<>]+)`

var (
	urlUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/?#"'<>]+@`)
	authValue   = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic)|\bbearer)\s+` + credentialValue)
	secretValue = regexp.MustCompile(`(?i)(\b(?:password|passwd|pwd|secret|token|api_key|access_key|x-clickhouse-key)["']?\s*[:=]\s*)` + credentialValue)
)

func redactDiagnostic(message string, limit int) string {
	message = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r):
			return r
		default:
			return -1
		}
	}, message)
	message = urlUserinfo.ReplaceAllString(message, "${1}***@")
	message = authValue.ReplaceAllString(message, "${1} ***")
	message = secretValue.ReplaceAllString(message, "${1}***")
	if len(message) <= limit {
		return message
	}
	const suffix = "..."
	n := limit - len(suffix)
	if n < 0 {
		return suffix[:limit]
	}
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n] + suffix
}
