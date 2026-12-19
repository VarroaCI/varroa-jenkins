package recordstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nats-io/nats.go"
)

// TestIsPermanentDataError pins the SQLSTATE classes that end a consumer
// message. A data exception (class 22) and a program limit (class 54) fail
// the same way on every attempt. Every other error keeps the retry.
func TestIsPermanentDataError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"NUL character in text", &pgconn.PgError{Code: "22021"}, true},
		{"NUL escape in jsonb", &pgconn.PgError{Code: "22P05"}, true},
		{"value too long for a column", &pgconn.PgError{Code: "22001"}, true},
		{"tsvector or index row too large", &pgconn.PgError{Code: "54000"}, true},
		{"wrapped data exception", fmt.Errorf("store a command refusal: %w", &pgconn.PgError{Code: "22021"}), true},
		{"no partition for the row", &pgconn.PgError{Code: "23514"}, false},
		{"unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, false},
		{"connection failure", &pgconn.PgError{Code: "08006"}, false},
		{"missing grant", &pgconn.PgError{Code: "42501"}, false},
		{"missing table", &pgconn.PgError{Code: "42P01"}, false},
		{"shutdown", &pgconn.PgError{Code: "57P01"}, false},
		{"context deadline", context.DeadlineExceeded, false},
		{"plain error", errors.New("closed pool"), false},
		{"nil", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPermanentDataError(tc.err); got != tc.want {
				t.Fatalf("isPermanentDataError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// installRaiseTrigger adds a BEFORE INSERT trigger on varroa.<table>. A row
// whose <column> value is "raise:<SQLSTATE>" makes the insert fail with that
// SQLSTATE, so a consumer test meets a real Postgres error of any class.
func installRaiseTrigger(t *testing.T, db *sql.DB, table, column string) {
	t.Helper()
	fn := "test_raise_" + table
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE FUNCTION varroa.%[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.%[2]s LIKE 'raise:%%' THEN
				RAISE EXCEPTION 'test refusal' USING ERRCODE = substr(NEW.%[2]s, 7);
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER %[1]s BEFORE INSERT ON varroa.%[3]s
			FOR EACH ROW EXECUTE FUNCTION varroa.%[1]s();
	`, fn, column, table)); err != nil {
		t.Fatalf("install the raise trigger on %s: %v", table, err)
	}
}

// fetchOne fetches one message from sub, or fails the test after five
// seconds. The wait covers the one-second backoff floor of a redelivery.
func fetchOne(t *testing.T, sub *nats.Subscription) *nats.Msg {
	t.Helper()
	msgs, err := sub.Fetch(1, nats.MaxWait(5*time.Second))
	if err != nil || len(msgs) != 1 {
		t.Fatalf("fetch one message: %d messages, error %v", len(msgs), err)
	}
	return msgs[0]
}

// assertNotTerminated fails the test when a termination advisory arrived.
func assertNotTerminated(t *testing.T, terminated <-chan struct{}, code string) {
	t.Helper()
	select {
	case <-terminated:
		t.Fatalf("SQLSTATE %s terminated the message, want a negative acknowledgement", code)
	default:
	}
}
