package ckexec

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/internal/errcodes"
)

var (
	ErrNoRows                  = errors.New("ckexec: no rows")
	ErrMissingCapability       = errors.New("ckexec: driver lacks required capability")
	ErrTransactionsUnsupported = errors.New("ckexec: transactions are unsupported")
	ErrEmbeddedPointerField    = errors.New("ckexec: struct contains unsupported embedded pointer field")
	validKinds                 = []ErrorKind{ErrorKindClientValidation, ErrorKindSession, ErrorKindInternal, ErrorKindDecode, ErrorKindRequestFailed, ErrorKindTimeout, ErrorKindAborted}
	validStates                = []ExecutionState{ExecutionStateNotSent, ExecutionStateRejected, ExecutionStateUnknown}
)

type (
	ErrorKind       string
	ExecutionState  string
	ServerException struct {
		Code                 int
		Name, Message, Stack string
		Nested               []*ServerException
	}
	Error struct {
		Kind                                   ErrorKind
		ExecutionState                         ExecutionState
		Message, Operation, QueryID, SessionID string
		ClickHouseCode                         int
		ClickHouseName                         string
		RequestTimeout                         time.Duration
		Exception                              *ServerException
		Cause                                  error
	}
	decodeBase  = Error
	DecodeError struct {
		decodeBase
		CauseValue                 any
		Path, Column, ExpectedType string
		RowIndex                   int
	}
	SafeErrorClassification struct {
		ErrorType, Kind, ExecutionState, StatusCode string
		ClickHouseCode                              int
	}
)

const (
	ErrorKindClientValidation ErrorKind      = "client_validation"
	ErrorKindSession          ErrorKind      = "session"
	ErrorKindInternal         ErrorKind      = "internal"
	ErrorKindDecode           ErrorKind      = "decode"
	ErrorKindRequestFailed    ErrorKind      = "request_failed"
	ErrorKindTimeout          ErrorKind      = "timeout"
	ErrorKindAborted          ErrorKind      = "aborted"
	ExecutionStateNotSent     ExecutionState = "not_sent"
	ExecutionStateRejected    ExecutionState = "rejected"
	ExecutionStateUnknown     ExecutionState = "unknown"
)

func (e *ServerException) Error() string {
	return cmp.Or(e.Message, e.Name, fmt.Sprintf("ClickHouse exception %d", e.Code))
}
func (e *Error) Unwrap() error { return e.Cause }
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := cmp.Or(strings.TrimPrefix(e.Message, "[ckexec] "), e.ClickHouseName, string(e.Kind), "error")
	if (e.ExecutionState == ExecutionStateUnknown || e.Kind == ErrorKindTimeout || e.Kind == ErrorKindAborted) && !strings.Contains(msg, "; execution state is unknown") {
		msg += "; execution state is unknown"
	}
	return "[ckexec] " + msg
}
func (d *DecodeError) As(target any) bool {
	if p, ok := target.(**Error); ok && d != nil {
		*p = &d.decodeBase
		return true
	}
	return false
}
func (d *DecodeError) Unwrap() error { return d.Cause }
func (d *DecodeError) Error() string {
	base := d.decodeBase
	if base.Message == "" {
		base.Message = fmt.Sprintf("decode %s (row %d, want %s): %v", cmp.Or(d.Path, d.Column), d.RowIndex, d.ExpectedType, d.Cause)
	}
	return base.Error()
}
func NewError(kind ErrorKind, state ExecutionState, message string, cause error) *Error {
	return &Error{Kind: kind, ExecutionState: state, Message: message, Cause: cause}
}
func NewDecodeError(path, column, expectedType string, rowIndex int, value any, cause error) *DecodeError {
	base := Error{Kind: ErrorKindDecode, ExecutionState: ExecutionStateRejected, Cause: cause}
	if ce, ok := errors.AsType[*Error](cause); ok && ce != nil {
		base = *ce
		base.Kind, base.ExecutionState = ErrorKindDecode, cmp.Or(base.ExecutionState, ExecutionStateRejected)
	}
	if base.Message == "" {
		base.Message = fmt.Sprintf("decode %s (row %d, want %s): %v", cmp.Or(path, column), rowIndex, expectedType, cause)
	}
	return &DecodeError{decodeBase: base, Path: path, Column: column, ExpectedType: expectedType, RowIndex: rowIndex, CauseValue: value}
}
func validationError(op, msg string, cause error) *Error {
	return &Error{Kind: ErrorKindClientValidation, ExecutionState: ExecutionStateNotSent, Message: msg, Operation: op, Cause: cause}
}
func sessionError(msg string, cause error) *Error {
	return NewError(ErrorKindSession, ExecutionStateNotSent, msg, cause)
}
func AsClickHouseError(err error) (*Error, bool) {
	if e, ok := errors.AsType[*Error](err); ok && e != nil && slices.Contains(validKinds, e.Kind) && slices.Contains(validStates, e.ExecutionState) {
		return e, true
	}
	return nil, false
}
func IsClickHouseError(err error) bool { _, ok := AsClickHouseError(err); return ok }
func IsDecodeError(err error) bool {
	d, ok := errors.AsType[*DecodeError](err)
	return ok && d != nil && d.Kind == ErrorKindDecode
}
func ClassifyError(err error) SafeErrorClassification {
	if err == nil {
		return SafeErrorClassification{}
	}
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil {
		return SafeErrorClassification{ErrorType: "Error"}
	}
	kind, state := "_OTHER", "_OTHER"
	if slices.Contains(validKinds, e.Kind) {
		kind = string(e.Kind)
	}
	if slices.Contains(validStates, e.ExecutionState) {
		state = string(e.ExecutionState)
	}
	out := SafeErrorClassification{ErrorType: kind, Kind: kind, ExecutionState: state}
	if e.ClickHouseCode != 0 {
		if name, found := errcodes.LookupClickHouseError(e.ClickHouseCode); found {
			out.ErrorType, out.StatusCode, out.ClickHouseCode = name, strconv.Itoa(e.ClickHouseCode), e.ClickHouseCode
		}
	}
	return out
}
