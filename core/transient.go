package core

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// NormalizeError maps dependency failures to the stable temporary_failure code
// without exposing driver details. It leaves application errors untouched.
func NormalizeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrTemporary) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrVersionConflict) ||
		errors.Is(err, ErrRequestConflict) || errors.Is(err, ErrPathConflict) || errors.Is(err, ErrTooLarge) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return temporaryf("operation was cancelled")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		code := pgErr.Code
		if strings.HasPrefix(code, "08") || strings.HasPrefix(code, "53") ||
			strings.HasPrefix(code, "57") || strings.HasPrefix(code, "40") {
			return temporaryf("database is temporarily unavailable")
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return temporaryf("dependency is temporarily unavailable")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return temporaryf("dependency connection was interrupted")
	}
	return err
}

// LatestSchemaVersion is the schema version this binary expects.
func LatestSchemaVersion() int { return migrations[len(migrations)-1].version }
