package recordstore

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// isPermanentDataError reports whether err is a Postgres error that a later
// attempt of the same write cannot clear. Class 22 is a data exception, such
// as a NUL character in a text or jsonb value. Class 54 is a program limit,
// such as an index row or a tsvector that is too large. A consumer ends such
// a message, because a redelivery fails the same way. Every other error, and
// an error that is not a Postgres error, keeps the retry.
func isPermanentDataError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "54")
}

// sqlState answers the SQLSTATE of err, or "" when err is not a Postgres
// error.
func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
