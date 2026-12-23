package ckexec

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/internal/errcodes"
)

// Sentinel errors returned by Layer 4 execution helpers and drivers.
var (
	ErrNoRows                  = errors.New("ckexec: no rows")
	ErrMultipleRows            = errors.New("ckexec: multiple rows")
	ErrMissingCapability       = errors.New("ckexec: driver lacks required capability")
	ErrTransactionsUnsupported = errors.New("ckexec: transactions are unsupported")
	ErrEmbeddedPointerField    = errors.New("ckexec: struct contains unsupported embedded pointer field")
)

// ErrorKind identifies the stage or cause of a failed ClickHouse operation.
type ErrorKind string

const (
	ErrorKindClientValidation ErrorKind = "client_validation"
	ErrorKindSession          ErrorKind = "session"
	ErrorKindInternal         ErrorKind = "internal"
	ErrorKindDecode           ErrorKind = "decode"
	ErrorKindRequestFailed    ErrorKind = "request_failed"
	ErrorKindTimeout          ErrorKind = "timeout"
	ErrorKindAborted          ErrorKind = "aborted"
)

// ExecutionState records what is known about execution on the ClickHouse server.
type ExecutionState string

const (
	ExecutionStateNotSent  ExecutionState = "not_sent"
	ExecutionStateRejected ExecutionState = "rejected"
	ExecutionStateUnknown  ExecutionState = "unknown"
)

// ServerException holds structured exception details returned by ClickHouse.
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

// Error describes a failed Layer 4 ClickHouse operation with closed telemetry fields
// and a 3-state execution certainty model (not_sent, rejected, unknown).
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
	message := e.Message
	if message == "" {
		var details []string
		switch {
		case e.ClickHouseCode != 0 && e.ClickHouseName != "":
			details = append(details, fmt.Sprintf("ClickHouse error %d (%s)", e.ClickHouseCode, e.ClickHouseName))
		case e.ClickHouseCode != 0:
			details = append(details, fmt.Sprintf("ClickHouse error %d", e.ClickHouseCode))
		case e.ClickHouseName != "":
			details = append(details, e.ClickHouseName)
		}
		if e.HTTPStatus != 0 {
			details = append(details, fmt.Sprintf("HTTP %d", e.HTTPStatus))
		}
		message = cmp.Or(strings.Join(details, ", "), string(e.Kind), "error")
	}
	const prefix = "[ckexec] "
	for strings.HasPrefix(message, prefix) {
		message = strings.TrimPrefix(message, prefix)
	}
	const unknown = "; execution state is unknown"
	if (e.ExecutionState == ExecutionStateUnknown || e.Kind == ErrorKindTimeout || e.Kind == ErrorKindAborted) && !strings.Contains(message, unknown) {
		message += unknown
	}
	return prefix + message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type decodeBase = Error

// DecodeError identifies the value and location at which row or block decoding failed.
type DecodeError struct {
	decodeBase
	CauseValue                 any
	Path, Column, ExpectedType string
	RowIndex                   int
}

func (d *DecodeError) As(target any) bool {
	p, ok := target.(**Error)
	if !ok || d == nil {
		return false
	}
	*p = &d.decodeBase
	return true
}

func (d *DecodeError) Error() string {
	if d == nil {
		return "<nil>"
	}
	base := d.decodeBase
	if base.Message == "" {
		var b strings.Builder
		if location := cmp.Or(d.Path, d.Column); location != "" {
			fmt.Fprintf(&b, "decode at %s", location)
		} else {
			b.WriteString("decode")
		}
		var meta []string
		if d.RowIndex >= 0 {
			meta = append(meta, fmt.Sprintf("row %d", d.RowIndex))
		}
		if d.ExpectedType != "" {
			meta = append(meta, fmt.Sprintf("want %s", d.ExpectedType))
		}
		if len(meta) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(meta, ", "))
		}
		if d.Cause != nil {
			fmt.Fprintf(&b, ": %v", d.Cause)
		}
		base.Message = b.String()
	}
	return base.Error()
}

func (d *DecodeError) Unwrap() error {
	if d == nil {
		return nil
	}
	return d.decodeBase.Unwrap()
}

// NewError constructs a structured Layer 4 Error.
func NewError(kind ErrorKind, state ExecutionState, message string, cause error) *Error {
	return &Error{Kind: kind, ExecutionState: state, Message: message, Cause: cause}
}

// NewDecodeError constructs a structured DecodeError at a specific path/column/row.
func NewDecodeError(path, column, expectedType string, rowIndex int, value any, cause error) *DecodeError {
	base := *NewError(ErrorKindDecode, ExecutionStateRejected, "", cause)
	if ce, ok := errors.AsType[*Error](cause); ok && ce != nil {
		base = *ce
		base.Kind = ErrorKindDecode
		if base.ExecutionState == "" {
			base.ExecutionState = ExecutionStateRejected
		}
	}
	return &DecodeError{
		decodeBase:   base,
		Path:         path,
		Column:       column,
		ExpectedType: expectedType,
		RowIndex:     rowIndex,
		CauseValue:   value,
	}
}

func validationError(op, msg string, cause error) *Error {
	e := NewError(ErrorKindClientValidation, ExecutionStateNotSent, msg, cause)
	e.Operation = op
	return e
}

func sessionError(msg string, cause error) *Error {
	return NewError(ErrorKindSession, ExecutionStateNotSent, msg, cause)
}

// AsClickHouseError finds a *ckexec.Error with a recognized kind and execution state.
func AsClickHouseError(err error) (*Error, bool) {
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil || closedKind(e.Kind) == "_OTHER" || closedState(e.ExecutionState) == "_OTHER" {
		return nil, false
	}
	return e, true
}

// IsClickHouseError reports whether err wraps a recognized *ckexec.Error.
func IsClickHouseError(err error) bool {
	_, ok := AsClickHouseError(err)
	return ok
}

// AsDecodeError finds a wrapped *DecodeError.
func AsDecodeError(err error) (*DecodeError, bool) {
	d, ok := errors.AsType[*DecodeError](err)
	if !ok || d == nil || d.Kind != ErrorKindDecode {
		return nil, false
	}
	return d, true
}

// IsDecodeError reports whether err wraps a *DecodeError.
func IsDecodeError(err error) bool {
	_, ok := AsDecodeError(err)
	return ok
}

// SafeErrorClassification contains only closed, bounded, low-cardinality telemetry values.
type SafeErrorClassification struct {
	ErrorType, Kind, ExecutionState, StatusCode string
	ClickHouseCode, HTTPStatus                  int
}

func closedKind(kind ErrorKind) string {
	switch kind {
	case ErrorKindClientValidation, ErrorKindSession, ErrorKindInternal, ErrorKindDecode,
		ErrorKindRequestFailed, ErrorKindTimeout, ErrorKindAborted:
		return string(kind)
	}
	return "_OTHER"
}

func closedState(state ExecutionState) string {
	switch state {
	case ExecutionStateNotSent, ExecutionStateRejected, ExecutionStateUnknown:
		return string(state)
	}
	return "_OTHER"
}

// ClassifyError projects err into the closed ClickHouse + HTTP telemetry vocabulary
// backed by internal/errcodes.
func ClassifyError(err error) SafeErrorClassification {
	if err == nil {
		return SafeErrorClassification{}
	}
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil {
		return SafeErrorClassification{ErrorType: "Error"}
	}
	kind := closedKind(e.Kind)
	out := SafeErrorClassification{
		ErrorType:      kind,
		Kind:           kind,
		ExecutionState: closedState(e.ExecutionState),
	}
	if e.ClickHouseCode != 0 {
		if name, found := errcodes.LookupClickHouseError(e.ClickHouseCode); found {
			out.ErrorType = name
			out.StatusCode = strconv.Itoa(e.ClickHouseCode)
			out.ClickHouseCode = e.ClickHouseCode
		}
	} else if errcodes.IsAssignedHTTPStatus(e.HTTPStatus) {
		out.StatusCode = strconv.Itoa(e.HTTPStatus)
		out.HTTPStatus = e.HTTPStatus
	}
	return out
}
