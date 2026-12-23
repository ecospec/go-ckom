package ckexec

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
)

// TraceContext represents a W3C Trace Context (traceparent + tracestate) carried
// across ckexec, ckotel, native TCP ClientInfo, HTTP headers, and slog records.
type TraceContext struct {
	TraceID    [16]byte
	SpanID     [8]byte
	TraceFlags byte
	TraceState string
	version    string
	suffix     string
}

// Valid reports whether t contains non-zero TraceID and SpanID and valid TraceState.
func (t TraceContext) Valid() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{} && validTraceState(t.TraceState)
}

// IsSampled reports whether the W3C sampled flag (bit 0) is set.
func (t TraceContext) IsSampled() bool { return t.TraceFlags&1 != 0 }

// TraceIDHex returns the 32-char lowercase hex encoding of TraceID (or "" if invalid).
func (t TraceContext) TraceIDHex() string {
	if !t.Valid() {
		return ""
	}
	return hex.EncodeToString(t.TraceID[:])
}

// SpanIDHex returns the 16-char lowercase hex encoding of SpanID (or "" if invalid).
func (t TraceContext) SpanIDHex() string {
	if !t.Valid() {
		return ""
	}
	return hex.EncodeToString(t.SpanID[:])
}

// FormatTraceparent formats a valid TraceContext into a W3C traceparent header value.
func FormatTraceparent(t TraceContext) string {
	if !t.Valid() {
		return ""
	}
	version := t.version
	if version == "" {
		version = "00"
	}
	return fmt.Sprintf("%s-%x-%x-%02x%s", version, t.TraceID, t.SpanID, t.TraceFlags, t.suffix)
}

// Traceparent formats t into a W3C traceparent header value.
func (t TraceContext) Traceparent() string { return FormatTraceparent(t) }

// Tracestate returns the validated W3C tracestate value when t is valid.
func (t TraceContext) Tracestate() string {
	if !t.Valid() {
		return ""
	}
	return t.TraceState
}

// ParseTraceparent parses a W3C traceparent string and optional tracestate value.
func ParseTraceparent(traceparent string, tracestate ...string) (TraceContext, error) {
	var state string
	if len(tracestate) > 0 {
		state = tracestate[0]
	}
	invalid := NewError(ErrorKindClientValidation, ExecutionStateNotSent, "invalid W3C trace context", nil)
	if len(traceparent) < 55 || traceparent[2] != '-' || traceparent[35] != '-' || traceparent[52] != '-' {
		return TraceContext{}, invalid
	}
	version := traceparent[:2]
	suffix := traceparent[55:]
	if version == "ff" || !lowerHex(version) || (suffix != "" &&
		(version == "00" || len(suffix) < 2 || suffix[0] != '-' ||
			strings.ContainsFunc(suffix, func(r rune) bool { return r <= ' ' || r >= 127 }))) {
		return TraceContext{}, invalid
	}
	traceID, spanID, flags := traceparent[3:35], traceparent[36:52], traceparent[53:55]
	if !lowerHex(traceID) || !lowerHex(spanID) || !lowerHex(flags) {
		return TraceContext{}, invalid
	}
	t := TraceContext{TraceState: state, suffix: suffix}
	if version != "00" {
		t.version = version
	}
	_, _ = hex.Decode(t.TraceID[:], []byte(traceID))
	_, _ = hex.Decode(t.SpanID[:], []byte(spanID))
	var flag [1]byte
	_, _ = hex.Decode(flag[:], []byte(flags))
	t.TraceFlags = flag[0]
	if !t.Valid() {
		return TraceContext{}, invalid
	}
	return t, nil
}

func lowerHex(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}

func validTraceState(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 512 {
		return false
	}
	seen := make(map[string]struct{})
	for member := range strings.SplitSeq(s, ",") {
		member = strings.Trim(member, " \t")
		if member == "" {
			continue
		}
		key, val, ok := strings.Cut(member, "=")
		key = strings.TrimRight(key, " \t")
		val = strings.TrimLeft(val, " \t")
		if !ok || !validTraceKey(key) || val == "" || len(val) > 256 ||
			strings.ContainsFunc(val, func(r rune) bool { return r < ' ' || r > '~' || r == '=' }) {
			return false
		}
		if _, duplicate := seen[key]; duplicate || len(seen) == 32 {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

func validTraceKey(key string) bool {
	part := func(s string, maxLen int, digitStart bool) bool {
		if s == "" || len(s) > maxLen {
			return false
		}
		for i, c := range s {
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' && (i > 0 || digitStart) ||
				i > 0 && strings.ContainsRune("_-*/", c) {
				continue
			}
			return false
		}
		return true
	}
	tenant, system, multi := strings.Cut(key, "@")
	if multi {
		return part(tenant, 241, true) && part(system, 14, false)
	}
	return part(key, 256, false)
}

type traceContextKey struct{}

// ContextWithTrace attaches a W3C TraceContext to ctx.
func ContextWithTrace(ctx context.Context, trace TraceContext) context.Context {
	return context.WithValue(ctx, traceContextKey{}, trace)
}

// TraceFromContext extracts a valid W3C TraceContext from ctx, if present.
func TraceFromContext(ctx context.Context) (TraceContext, bool) {
	if ctx == nil {
		return TraceContext{}, false
	}
	t, ok := ctx.Value(traceContextKey{}).(TraceContext)
	return t, ok && t.Valid()
}
