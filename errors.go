package ckom

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/errcodes"
)

// ErrorKind identifies the stage or cause of a failed operation.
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

// ExecutionState records what is known about execution on the server.
type ExecutionState string

const (
	ExecutionStateNotSent  ExecutionState = "not_sent"
	ExecutionStateRejected ExecutionState = "rejected"
	ExecutionStateUnknown  ExecutionState = "unknown"
)

// ServerException holds the details returned by ClickHouse, with a symbolic name when available.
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

// Error describes a failed ckom operation.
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
	const prefix = "[ckom] "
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

// DecodeError identifies the value and location at which decoding failed.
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
		if location := cmp.Or(d.Path, d.Column); location != "" {
			base.Message = fmt.Sprintf("decode at %s", location)
		}
	}
	return base.Error()
}

func (d *DecodeError) Unwrap() error {
	if d == nil {
		return nil
	}
	return d.decodeBase.Unwrap()
}

func newError(kind ErrorKind, state ExecutionState, message string, cause error) *Error {
	return &Error{Kind: kind, ExecutionState: state, Message: message, Cause: cause}
}

func newDecodeError(path, column, expectedType string, rowIndex int, value any, cause error) *DecodeError {
	return &DecodeError{
		decodeBase: *newError(ErrorKindDecode, ExecutionStateRejected, "", cause),
		Path:       path, Column: column, ExpectedType: expectedType, RowIndex: rowIndex, CauseValue: value,
	}
}

func validationError(operation string, cause error) *Error {
	e := newError(ErrorKindClientValidation, ExecutionStateNotSent, cause.Error(), cause)
	e.Operation = operation
	return e
}

// AsClickHouseError finds a ckom error with a recognized kind and execution state.
func AsClickHouseError(err error) (*Error, bool) {
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil || closedKind(e.Kind) == "_OTHER" || closedState(e.ExecutionState) == "_OTHER" {
		return nil, false
	}
	return e, true
}

func IsClickHouseError(err error) bool {
	_, ok := AsClickHouseError(err)
	return ok
}

// AsDecodeError finds a wrapped decode error.
func AsDecodeError(err error) (*DecodeError, bool) {
	d, ok := errors.AsType[*DecodeError](err)
	if !ok || d == nil || d.Kind != ErrorKindDecode {
		return nil, false
	}
	return d, true
}

func IsDecodeError(err error) bool {
	_, ok := AsDecodeError(err)
	return ok
}

// SafeErrorClassification contains only closed, bounded telemetry values.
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

// ClassifyError projects an error into the closed telemetry vocabulary.
func ClassifyError(err error) SafeErrorClassification {
	if err == nil {
		return SafeErrorClassification{}
	}
	e, ok := errors.AsType[*Error](err)
	if !ok || e == nil {
		return SafeErrorClassification{ErrorType: "Error"}
	}
	kind := closedKind(e.Kind)
	out := SafeErrorClassification{ErrorType: kind, Kind: kind, ExecutionState: closedState(e.ExecutionState)}
	if e.ClickHouseCode != 0 {
		if name, ok := errcodes.LookupClickHouseError(e.ClickHouseCode); ok {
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
