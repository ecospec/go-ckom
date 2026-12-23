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
	ErrMultipleRows            = errors.New("ckexec: multiple rows")
	ErrMissingCapability       = errors.New("ckexec: driver lacks required capability")
	ErrTransactionsUnsupported = errors.New("ckexec: transactions are unsupported")
	ErrEmbeddedPointerField    = errors.New("ckexec: struct contains unsupported embedded pointer field")
)

type (
	ErrorKind      string
	ExecutionState string
)

const (
	ErrorKindClientValidation ErrorKind = "client_validation"
	ErrorKindSession          ErrorKind = "session"
	ErrorKindInternal         ErrorKind = "internal"
	ErrorKindDecode           ErrorKind = "decode"
	ErrorKindRequestFailed    ErrorKind = "request_failed"
	ErrorKindTimeout          ErrorKind = "timeout"
	ErrorKindAborted          ErrorKind = "aborted"

	ExecutionStateNotSent  ExecutionState = "not_sent"
	ExecutionStateRejected ExecutionState = "rejected"
	ExecutionStateUnknown  ExecutionState = "unknown"
)

type ServerException struct {
	Code                 int
	Name, Message, Stack string
	Nested               []*ServerException
}

func (e *ServerException) Error() string {
	if e == nil {
		return "<nil>"
	}
	return cmp.Or(e.Message, e.Name, fmt.Sprintf("ClickHouse exception %d", e.Code))
}

type Error struct {
	Kind                                   ErrorKind
	ExecutionState                         ExecutionState
	Message, Operation, QueryID, SessionID string
	HTTPStatus, ClickHouseCode             int
	ClickHouseName, ResponseText           string
	RequestTimeout                         time.Duration
	Exception                              *ServerException
	Cause                                  error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := e.Message
	if msg == "" {
		var details []string
		if e.ClickHouseCode != 0 && e.ClickHouseName != "" {
			details = append(details, fmt.Sprintf("ClickHouse error %d (%s)", e.ClickHouseCode, e.ClickHouseName))
		} else if e.ClickHouseCode != 0 {
			details = append(details, fmt.Sprintf("ClickHouse error %d", e.ClickHouseCode))
		} else if e.ClickHouseName != "" {
			details = append(details, e.ClickHouseName)
		}
		if e.HTTPStatus != 0 {
			details = append(details, fmt.Sprintf("HTTP %d", e.HTTPStatus))
		}
		msg = cmp.Or(strings.Join(details, ", "), string(e.Kind), "error")
	}
	for strings.HasPrefix(msg, "[ckexec] ") {
		msg = strings.TrimPrefix(msg, "[ckexec] ")
	}
	if (e.ExecutionState == ExecutionStateUnknown || e.Kind == ErrorKindTimeout || e.Kind == ErrorKindAborted) && !strings.Contains(msg, "; execution state is unknown") {
		msg += "; execution state is unknown"
	}
	return "[ckexec] " + msg
}
func (e *Error) Unwrap() error {
	if e != nil {
		return e.Cause
	}
	return nil
}

type decodeBase = Error
type DecodeError struct {
	decodeBase
	CauseValue                 any
	Path, Column, ExpectedType string
	RowIndex                   int
}

func (d *DecodeError) As(target any) bool {
	if p, ok := target.(**Error); ok && d != nil {
		*p = &d.decodeBase
		return true
	}
	return false
}
func (d *DecodeError) Unwrap() error {
	if d != nil {
		return d.decodeBase.Unwrap()
	}
	return nil
}
func (d *DecodeError) Error() string {
	if d == nil {
		return "<nil>"
	}
	base := d.decodeBase
	if base.Message == "" {
		base.Message = "decode"
		if loc := cmp.Or(d.Path, d.Column); loc != "" {
			base.Message += " at " + loc
		}
		var meta []string
		if d.RowIndex >= 0 {
			meta = append(meta, fmt.Sprintf("row %d", d.RowIndex))
		}
		if d.ExpectedType != "" {
			meta = append(meta, "want "+d.ExpectedType)
		}
		if len(meta) > 0 {
			base.Message += " (" + strings.Join(meta, ", ") + ")"
		}
		if d.Cause != nil {
			base.Message += ": " + d.Cause.Error()
		}
	}
	return base.Error()
}
func NewError(kind ErrorKind, state ExecutionState, message string, cause error) *Error {
	return &Error{Kind: kind, ExecutionState: state, Message: message, Cause: cause}
}
func NewDecodeError(path, column, expectedType string, rowIndex int, value any, cause error) *DecodeError {
	base := *NewError(ErrorKindDecode, ExecutionStateRejected, "", cause)
	if ce, ok := errors.AsType[*Error](cause); ok && ce != nil {
		base = *ce
		base.Kind, base.ExecutionState = ErrorKindDecode, cmp.Or(base.ExecutionState, ExecutionStateRejected)
	}
	return &DecodeError{decodeBase: base, Path: path, Column: column, ExpectedType: expectedType, RowIndex: rowIndex, CauseValue: value}
}
func validationError(op, msg string, cause error) *Error {
	return &Error{Kind: ErrorKindClientValidation, ExecutionState: ExecutionStateNotSent, Message: msg, Operation: op, Cause: cause}
}
func sessionError(msg string, cause error) *Error {
	return NewError(ErrorKindSession, ExecutionStateNotSent, msg, cause)
}

var (
	validKinds  = []ErrorKind{ErrorKindClientValidation, ErrorKindSession, ErrorKindInternal, ErrorKindDecode, ErrorKindRequestFailed, ErrorKindTimeout, ErrorKindAborted}
	validStates = []ExecutionState{ExecutionStateNotSent, ExecutionStateRejected, ExecutionStateUnknown}
)

func closedEnum[T ~string](v T, allowed []T) string {
	if slices.Contains(allowed, v) {
		return string(v)
	}
	return "_OTHER"
}
func AsClickHouseError(err error) (*Error, bool) {
	if e, ok := errors.AsType[*Error](err); ok && e != nil && slices.Contains(validKinds, e.Kind) && slices.Contains(validStates, e.ExecutionState) {
		return e, true
	}
	return nil, false
}
func IsClickHouseError(err error) bool { _, ok := AsClickHouseError(err); return ok }
func AsDecodeError(err error) (*DecodeError, bool) {
	if d, ok := errors.AsType[*DecodeError](err); ok && d != nil && d.Kind == ErrorKindDecode {
		return d, true
	}
	return nil, false
}
func IsDecodeError(err error) bool { _, ok := AsDecodeError(err); return ok }

type SafeErrorClassification struct {
	ErrorType, Kind, ExecutionState, StatusCode string
	ClickHouseCode, HTTPStatus                  int
}

func ClassifyError(err error) SafeErrorClassification {
	if err == nil {
		return SafeErrorClassification{}
	}
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil {
		return SafeErrorClassification{ErrorType: "Error"}
	}
	kind := closedEnum(e.Kind, validKinds)
	out := SafeErrorClassification{ErrorType: kind, Kind: kind, ExecutionState: closedEnum(e.ExecutionState, validStates)}
	if e.ClickHouseCode != 0 {
		if name, found := errcodes.LookupClickHouseError(e.ClickHouseCode); found {
			out.ErrorType, out.StatusCode, out.ClickHouseCode = name, strconv.Itoa(e.ClickHouseCode), e.ClickHouseCode
		}
	} else if errcodes.IsAssignedHTTPStatus(e.HTTPStatus) {
		out.StatusCode, out.HTTPStatus = strconv.Itoa(e.HTTPStatus), e.HTTPStatus
	}
	return out
}
