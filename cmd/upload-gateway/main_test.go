package main

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestEnvDurationStrict(t *testing.T) {
	const fallback = 2 * time.Minute
	t.Setenv("PHOTO_TEST_DURATION", "45s")
	got, err := envDurationStrict("PHOTO_TEST_DURATION", fallback)
	if err != nil || got != 45*time.Second {
		t.Fatalf("envDurationStrict valid value = %s, err=%v", got, err)
	}

	t.Setenv("PHOTO_TEST_DURATION", "not-a-duration")
	if _, err := envDurationStrict("PHOTO_TEST_DURATION", fallback); err == nil {
		t.Fatal("invalid duration silently used fallback")
	}

	t.Setenv("PHOTO_TEST_DURATION", "0s")
	if _, err := envDurationStrict("PHOTO_TEST_DURATION", fallback); err == nil {
		t.Fatal("zero duration silently used fallback")
	}
}

func TestEnvIntRejectsArchitectureOverflow(t *testing.T) {
	if strconv.IntSize != 32 {
		t.Skip("int64 to int overflow is only representable on 32-bit targets")
	}
	t.Setenv("PHOTO_TEST_INT", "2147483648")
	if _, err := envInt("PHOTO_TEST_INT", 1); err == nil {
		t.Fatal("envInt accepted a value larger than math.MaxInt")
	}
}

type mediaKeyRecord struct{ id string }

func (db *mediaKeyRecord) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	if db.id == "" {
		db.id = args[0].(string)
	}
	return pgconn.CommandTag{}, nil
}

func (db *mediaKeyRecord) QueryRow(context.Context, string, ...any) pgx.Row { return db }

func (db *mediaKeyRecord) Scan(dest ...any) error {
	*dest[0].(*string) = db.id
	return nil
}

func TestStartupChecksMediaKeyID(t *testing.T) {
	db := new(mediaKeyRecord)
	const first, different = "0123456789abcdef", "fedcba9876543210"
	if err := checkMediaKey(t.Context(), db, first); err != nil {
		t.Fatalf("register first key: %v", err)
	}
	if err := checkMediaKey(t.Context(), db, first); err != nil {
		t.Fatalf("accept recorded key: %v", err)
	}
	if err := checkMediaKey(t.Context(), db, different); err == nil {
		t.Fatal("accepted a different key")
	}
	if db.id != first {
		t.Fatalf("recorded key changed to %q", db.id)
	}
}
