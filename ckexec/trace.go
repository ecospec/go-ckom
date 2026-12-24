package ckexec

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
)

type (
	TraceContext struct {
		TraceID         [16]byte
		SpanID          [8]byte
		TraceFlags      byte
		TraceState      string
		version, suffix string
	}
	traceContextKey struct{}
)

func (t TraceContext) Valid() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{} && len(t.TraceState) <= 512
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
func ParseTraceparent(tp string, tracestate ...string) (TraceContext, error) {
	state := ""
	if len(tracestate) > 0 {
		state = tracestate[0]
	}
	bad := NewError(ErrorKindClientValidation, ExecutionStateNotSent, "invalid W3C trace context", nil)
	if len(tp) < 55 || tp[2] != '-' || tp[35] != '-' || tp[52] != '-' {
		return TraceContext{}, bad
	}
	ver, tid, sid, flg, sfx := tp[:2], tp[3:35], tp[36:52], tp[53:55], tp[55:]
	if ver == "ff" || strings.ContainsFunc(ver+tid+sid+flg, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }) ||
		(sfx != "" && (ver == "00" || len(sfx) < 2 || sfx[0] != '-')) {
		return TraceContext{}, bad
	}
	raw, _ := hex.DecodeString(tid + sid + flg)
	t := TraceContext{TraceID: [16]byte(raw[:16]), SpanID: [8]byte(raw[16:24]), TraceFlags: raw[24], TraceState: state, suffix: sfx}
	if ver != "00" {
		t.version = ver
	}
	if !t.Valid() {
		return TraceContext{}, bad
	}
	return t, nil
}
func ContextWithTrace(ctx context.Context, trace TraceContext) context.Context {
	return context.WithValue(ctx, traceContextKey{}, trace)
}
func TraceFromContext(ctx context.Context) (t TraceContext, ok bool) {
	if ctx != nil {
		t, ok = ctx.Value(traceContextKey{}).(TraceContext)
	}
	return t, ok && t.Valid()
}
