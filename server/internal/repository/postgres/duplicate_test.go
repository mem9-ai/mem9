package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsDuplicateKeyReadsTheErrorCode(t *testing.T) {
	for err, want := range map[error]bool{
		fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"}): true,
		&pgconn.PgError{Code: "23502"}:                           false,
		errors.New("read tcp 10.0.0.1:23505: connection reset"):  false,
	} {
		if got := isDuplicateKey(err); got != want {
			t.Errorf("isDuplicateKey(%v) = %v", err, got)
		}
	}
	if isDuplicateKey(nil) {
		t.Error("no error counts as a duplicate")
	}
}
