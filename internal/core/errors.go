package core

import (
	"context"
	"errors"
)

// Stable machine-readable error codes matching CLI v1 contract.
const (
	ErrCodeInvalidArgument = "invalid_argument"
	ErrCodeNotFound        = "not_found"
	ErrCodeNotRegistered   = "not_registered"
	ErrCodePathInvalid     = "path_invalid"
	ErrCodeRootOffline     = "root_offline"
	ErrCodeIndexNotReady   = "index_not_ready"
	ErrCodeFormatMismatch  = "format_mismatch"
	ErrCodeBusy            = "busy"
	ErrCodePartial         = "partial"
	ErrCodeDesktopMissing  = "desktop_missing"
	ErrCodeRequestConflict = "request_conflict"
	ErrCodeInterrupted     = "interrupted"
	ErrCodeInternal        = "internal"
)

// Exit codes matching CLI v1 contract.
const (
	ExitOK              = 0
	ExitInternal        = 1
	ExitInvalidArgument = 2
	ExitPathOrRegistry  = 3
	ExitIndexNotReady   = 4
	ExitBusy            = 5
	ExitPartial         = 6
	ExitTargetInvalid   = 7
	ExitReceiptUnknown  = 8
	ExitInterrupted     = 130
)

// Error is a typed core error carrying stable code, retryability, and exit code.
type Error struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Action    string `json:"action,omitempty"`
	Message   string `json:"message"`
	Exit      int    `json:"-"`
	Cause     error  `json:"-"`
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return e.Message + ": " + e.Cause.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Cause
}

// NewError creates a structured core Error.
func NewError(code string, exit int, retryable bool, action, message string, cause error) *Error {
	return &Error{
		Code:      code,
		Retryable: retryable,
		Action:    action,
		Message:   message,
		Exit:      exit,
		Cause:     cause,
	}
}

// AsError extracts a *Error from err, wrapping untyped errors as internal.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return NewError(ErrCodeInterrupted, ExitInterrupted, true, "retry", "操作已取消", err)
	}
	var ce *Error
	if errors.As(err, &ce) {
		return ce
	}
	return NewError(ErrCodeInternal, ExitInternal, false, "", err.Error(), err)
}

// ExitCodeFor returns the CLI exit code corresponding to err.
func ExitCodeFor(err error) int {
	if err == nil {
		return ExitOK
	}
	ce := AsError(err)
	if ce.Exit > 0 {
		return ce.Exit
	}
	return ExitInternal
}
