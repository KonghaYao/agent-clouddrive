// Package core implements the generic, product-agnostic Agent CloudDrive
// model: spaces, folders, files, immutable versions, blobs, shares, search,
// grants and lifecycle. It has no dependency on HTTP, MCP or any product SDK.
package core

import (
	"errors"
	"fmt"
)

// Error is a stable, machine-readable API error. Sentinels are compared with
// errors.Is; callers must not match on message text.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

var (
	ErrInvalid         = &Error{Code: "invalid_input"}
	ErrUnauthorized    = &Error{Code: "unauthorized"}
	ErrForbidden       = &Error{Code: "forbidden"}
	ErrNotFound        = &Error{Code: "not_found"}
	ErrVersionConflict = &Error{Code: "version_conflict"}
	ErrRequestConflict = &Error{Code: "request_conflict"}
	ErrPathConflict    = &Error{Code: "path_conflict"}
	ErrTooLarge        = &Error{Code: "too_large"}
	ErrTemporary       = &Error{Code: "temporary_failure"}
	ErrInternal        = &Error{Code: "internal_error"}
)

// Code returns the stable error code or internal_error for unknown failures.
func Code(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ErrInternal.Code
}

// Message returns a safe message for an API response. Unknown errors never
// expose driver or storage details.
func Message(err error) string {
	var e *Error
	if errors.As(err, &e) {
		if e.Message != "" {
			return e.Message
		}
		return e.Code
	}
	return "internal error"
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func forbiddenf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, args...))
}

func notFoundf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrNotFound, fmt.Sprintf(format, args...))
}

func conflictf(sentinel error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", sentinel, fmt.Sprintf(format, args...))
}

func temporaryf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTemporary, fmt.Sprintf(format, args...))
}
