package ckom

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestErrorFormattingAndMatching(t *testing.T) {
	cause := errors.New("underlying failure")
	for _, kind := range []ErrorKind{ErrorKindClientValidation, ErrorKindSession, ErrorKindInternal, ErrorKindDecode, ErrorKindRequestFailed, ErrorKindTimeout, ErrorKindAborted} {
		for _, state := range []ExecutionState{ExecutionStateNotSent, ExecutionStateRejected, ExecutionStateUnknown} {
			e := newError(kind, state, "[ckom] [ckom] operation failed", cause)
			err := fmt.Errorf("wrapped: %w", e)
			wantUnknown := state == ExecutionStateUnknown || kind == ErrorKindAborted || kind == ErrorKindTimeout
			if msg := e.Error(); strings.Count(msg, "[ckom] ") != 1 || strings.Contains(msg, "execution state is unknown") != wantUnknown {
				t.Errorf("%s/%s: %q", kind, state, msg)
			}
			if got, ok := AsClickHouseError(err); !ok || got != e || !IsClickHouseError(err) || !errors.Is(err, cause) {
				t.Errorf("failed to unwrap %v", err)
			}
			if got := ClassifyError(err); got.Kind != string(kind) || got.ExecutionState != string(state) {
				t.Errorf("wrong classification: %+v", got)
			}
		}
	}
	for _, tc := range []struct {
		e    *Error
		want string
	}{
		{nil, "<nil>"}, {&Error{}, "[ckom] error"}, {&Error{Kind: ErrorKindSession}, "[ckom] session"},
		{&Error{ClickHouseCode: 60, ClickHouseName: "UNKNOWN_TABLE", HTTPStatus: 404}, "[ckom] ClickHouse error 60 (UNKNOWN_TABLE), HTTP 404"},
		{&Error{ClickHouseCode: 60}, "[ckom] ClickHouse error 60"},
		{&Error{ClickHouseName: "UNKNOWN_TABLE"}, "[ckom] UNKNOWN_TABLE"},
		{&Error{HTTPStatus: 503}, "[ckom] HTTP 503"},
		{&Error{Message: "timed out; execution state is unknown", ExecutionState: ExecutionStateUnknown}, "[ckom] timed out; execution state is unknown"},
	} {
		if got := tc.e.Error(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	for _, tc := range []struct {
		e    *ServerException
		want string
	}{
		{nil, "<nil>"}, {&ServerException{Code: 60}, "ClickHouse exception 60"},
		{&ServerException{Name: "UNKNOWN_TABLE"}, "UNKNOWN_TABLE"}, {&ServerException{Message: "table missing"}, "table missing"},
	} {
		if got := tc.e.Error(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestDecodeErrorEmbedding(t *testing.T) {
	cause := errors.New("bad int")
	e := newDecodeError("result[2].id", "id", "UInt32", 2, "wrong", cause)
	err := fmt.Errorf("wrapped: %w", e)
	var base *Error
	if !errors.As(err, &base) || base.Kind != ErrorKindDecode || base.ExecutionState != ExecutionStateRejected || !errors.Is(e, cause) {
		t.Fatalf("failed to expose base and cause: %v", err)
	}
	if got, ok := AsDecodeError(err); !ok || got != e || !IsDecodeError(err) || !IsClickHouseError(err) {
		t.Fatalf("failed to identify decode error: %v", err)
	}
	if e.Error() != "[ckom] decode at result[2].id" || e.CauseValue != "wrong" || e.ExpectedType != "UInt32" || e.RowIndex != 2 {
		t.Fatalf("wrong decode error detail: %+v", e)
	}
	e.Path = ""
	if e.Error() != "[ckom] decode at id" {
		t.Fatal(e.Error())
	}
	e.Column = ""
	if e.Error() != "[ckom] decode" {
		t.Fatal(e.Error())
	}
	e.Message = "[ckom] custom"
	if e.Error() != "[ckom] custom" {
		t.Fatal(e.Error())
	}
	if (*Error)(nil).Unwrap() != nil || (*DecodeError)(nil).Unwrap() != nil || e.As(new(*ServerException)) || (*DecodeError)(nil).Error() != "<nil>" || (*DecodeError)(nil).As(&base) {
		t.Fatal("invalid decode error match")
	}
	e.Kind = ErrorKindSession
	if IsDecodeError(e) || IsDecodeError(cause) || IsDecodeError((*DecodeError)(nil)) {
		t.Fatal("accepted invalid decode error")
	}
}

func TestClassifyErrorClosedVocabulary(t *testing.T) {
	e := &Error{
		Kind: ErrorKindRequestFailed, ExecutionState: ExecutionStateRejected,
		ClickHouseCode: 60, HTTPStatus: 404, ClickHouseName: "raw exception", Message: "private message",
		ResponseText: "private body", QueryID: "secret query id", SessionID: "secret session id",
		Exception: &ServerException{Stack: "private stack"}, Cause: errors.New("private cause"),
	}
	for _, tc := range []struct {
		code, status int
		kind         ErrorKind
		state        ExecutionState
		want         SafeErrorClassification
	}{
		{60, 404, ErrorKindRequestFailed, ExecutionStateRejected, SafeErrorClassification{"UNKNOWN_TABLE", "request_failed", "rejected", "60", 60, 0}},
		{987654, 404, ErrorKindRequestFailed, ExecutionStateRejected, SafeErrorClassification{"request_failed", "request_failed", "rejected", "", 0, 0}},
		{0, 404, ErrorKindRequestFailed, ExecutionStateRejected, SafeErrorClassification{"request_failed", "request_failed", "rejected", "404", 0, 404}},
		{0, 499, "tenant-name", "raw state", SafeErrorClassification{"_OTHER", "_OTHER", "_OTHER", "", 0, 0}},
		{0, 0, "", "", SafeErrorClassification{"_OTHER", "_OTHER", "_OTHER", "", 0, 0}},
	} {
		e.ClickHouseCode, e.HTTPStatus, e.Kind, e.ExecutionState = tc.code, tc.status, tc.kind, tc.state
		if got := ClassifyError(fmt.Errorf("wrapper: %w", e)); got != tc.want {
			t.Errorf("got %+v, want %+v", got, tc.want)
		}
		if tc.want.Kind == "_OTHER" && IsClickHouseError(e) {
			t.Error("accepted invalid ckom error")
		}
	}
	for _, err := range []error{errors.New("raw secret"), (*Error)(nil)} {
		if got := ClassifyError(err); got != (SafeErrorClassification{ErrorType: "Error"}) || IsClickHouseError(err) {
			t.Errorf("unexpected generic classification %+v", got)
		}
	}
	if got := ClassifyError(nil); got != (SafeErrorClassification{}) {
		t.Errorf("nil: %+v", got)
	}
	if IsClickHouseError(&Error{Kind: ErrorKindSession}) {
		t.Fatal("missing execution state accepted")
	}
	if got := ClassifyError(newDecodeError("", "", "", 0, nil, nil)); got.ErrorType != "decode" {
		t.Fatal(got)
	}
}
