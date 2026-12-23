package tcp

import (
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

type TraceContext struct {
	TraceID    [16]byte
	SpanID     [8]byte
	TraceState string
	TraceFlags byte
}

func (t TraceContext) validIDs() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{}
}

var traceParentPattern = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}`)
var traceKeyPattern = regexp.MustCompile(`^([a-z][a-z0-9_*/-]{0,255}|[a-z0-9][a-z0-9_*/-]{0,240}@[a-z][a-z0-9_*/-]{0,13})$`)

// ParseTraceContext parses W3C traceparent and tracestate header values.
func ParseTraceContext(traceparent, tracestate string) (TraceContext, error) {
	var out TraceContext
	if traceparent == "" && tracestate == "" {
		return out, nil
	}
	if !traceParentPattern.MatchString(traceparent) || traceparent[:2] == "ff" ||
		(len(traceparent) > 55 && (traceparent[:2] == "00" || traceparent[55] != '-')) {
		return out, errors.New("tcp: invalid W3C traceparent")
	}
	_, _ = hex.Decode(out.TraceID[:], []byte(traceparent[3:35]))
	_, _ = hex.Decode(out.SpanID[:], []byte(traceparent[36:52]))
	var flags [1]byte
	_, _ = hex.Decode(flags[:], []byte(traceparent[53:55]))
	if !out.validIDs() {
		return TraceContext{}, errors.New("tcp: invalid W3C trace or span ID")
	}
	if err := validateTraceState(tracestate); err != nil {
		return TraceContext{}, err
	}
	out.TraceState, out.TraceFlags = tracestate, flags[0]
	return out, nil
}

func validateTraceState(state string) error {
	if state == "" {
		return nil
	}
	seen := make(map[string]bool)
	members := 0
	for member := range strings.SplitSeq(state, ",") {
		members++
		if members > 32 || len(state) > 512 {
			return errors.New("tcp: W3C tracestate exceeds limits")
		}
		member = strings.Trim(member, " \t")
		if member == "" {
			continue // W3C permits empty list members.
		}
		key, value, ok := strings.Cut(member, "=")
		key = strings.TrimRight(key, " \t")
		value = strings.TrimLeft(value, " \t")
		if !ok || !traceKeyPattern.MatchString(key) || seen[key] || len(value) == 0 || len(value) > 256 ||
			strings.IndexFunc(value, func(r rune) bool { return r < ' ' || r > '~' || r == '=' }) >= 0 {
			return errors.New("tcp: invalid W3C tracestate")
		}
		seen[key] = true
	}
	return nil
}
