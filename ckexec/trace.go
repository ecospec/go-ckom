package ckexec

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
)

type TraceContext struct {
	TraceID         [16]byte
	SpanID          [8]byte
	TraceFlags      byte
	TraceState      string
	version, suffix string
}

func (t TraceContext) Valid() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{} && validTraceState(t.TraceState)
}
func (t TraceContext) IsSampled() bool     { return t.TraceFlags&1 != 0 }
func (t TraceContext) Traceparent() string { return FormatTraceparent(t) }
func (t TraceContext) TraceIDHex() string  { return t.validOr(hex.EncodeToString(t.TraceID[:])) }
func (t TraceContext) SpanIDHex() string   { return t.validOr(hex.EncodeToString(t.SpanID[:])) }
func (t TraceContext) Tracestate() string  { return t.validOr(t.TraceState) }
func (t TraceContext) validOr(s string) string {
	if !t.Valid() {
		return ""
	}
	return s
}
func FormatTraceparent(t TraceContext) string {
	return t.validOr(fmt.Sprintf("%s-%x-%x-%02x%s", cmp.Or(t.version, "00"), t.TraceID, t.SpanID, t.TraceFlags, t.suffix))
}

func ParseTraceparent(traceparent string, tracestate ...string) (TraceContext, error) {
	state := ""
	if len(tracestate) > 0 {
		state = tracestate[0]
	}
	invalid := NewError(ErrorKindClientValidation, ExecutionStateNotSent, "invalid W3C trace context", nil)
	if len(traceparent) < 55 || traceparent[2] != '-' || traceparent[35] != '-' || traceparent[52] != '-' {
		return TraceContext{}, invalid
	}
	ver, tid, sid, flg, sfx := traceparent[:2], traceparent[3:35], traceparent[36:52], traceparent[53:55], traceparent[55:]
	if ver == "ff" || strings.ContainsFunc(ver+tid+sid+flg, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }) ||
		(sfx != "" && (ver == "00" || len(sfx) < 2 || sfx[0] != '-' || strings.ContainsFunc(sfx, func(r rune) bool { return r <= ' ' || r >= 127 }))) {
		return TraceContext{}, invalid
	}
	raw, _ := hex.DecodeString(tid + sid + flg)
	t := TraceContext{TraceID: [16]byte(raw[:16]), SpanID: [8]byte(raw[16:24]), TraceFlags: raw[24], TraceState: state, suffix: sfx}
	if ver != "00" {
		t.version = ver
	}
	if !t.Valid() {
		return TraceContext{}, invalid
	}
	return t, nil
}

func validTraceState(s string) bool {
	if len(s) == 0 || len(s) > 512 {
		return s == ""
	}
	seen := make(map[string]struct{})
	part := func(p string, maxLen int, digitStart bool) bool {
		return p != "" && len(p) <= maxLen && !strings.ContainsFunc(p, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < '0' || c > '9') && !strings.ContainsRune("_-*/", c)
		}) && ((p[0] >= 'a' && p[0] <= 'z') || (digitStart && p[0] >= '0' && p[0] <= '9'))
	}
	for member := range strings.SplitSeq(s, ",") {
		if member = strings.Trim(member, " \t"); member == "" {
			continue
		}
		key, val, ok := strings.Cut(member, "=")
		key, val = strings.TrimRight(key, " \t"), strings.TrimLeft(val, " \t")
		validKey := part(key, 256, false)
		if tenant, sys, multi := strings.Cut(key, "@"); multi {
			validKey = part(tenant, 241, true) && part(sys, 14, false)
		}
		if !ok || !validKey || val == "" || len(val) > 256 || strings.ContainsFunc(val, func(r rune) bool { return r < ' ' || r > '~' || r == '=' }) {
			return false
		}
		if _, dup := seen[key]; dup || len(seen) == 32 {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

type traceContextKey struct{}

func ContextWithTrace(ctx context.Context, trace TraceContext) context.Context {
	return context.WithValue(ctx, traceContextKey{}, trace)
}
func TraceFromContext(ctx context.Context) (t TraceContext, ok bool) {
	if ctx != nil {
		t, ok = ctx.Value(traceContextKey{}).(TraceContext)
	}
	return t, ok && t.Valid()
}
