package crashrecovery

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestLedgerLoopback(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgres://localhost:5432/test?sslmode=prefer": "127.0.0.1",
		"host=localhost sslmode=allow":                  "127.0.0.1",
		"host=127.0.0.2 sslmode=disable":                "127.0.0.2",
		"postgres://[::1]/test?sslmode=disable":         "::1",
	} {
		cfg, err := ledgerConfig(dsn)
		if err != nil || cfg.Host != want {
			t.Fatalf("expected host %s, error %v", want, err)
		}
		for _, fb := range cfg.Fallbacks {
			if fb.Host != want {
				t.Fatal("fallback host not pinned")
			}
		}
	}
	for _, dsn := range []string{
		"", "host=::", "host=/tmp", "host=0.0.0.0", "host=example.org",
		"host=localhost,127.0.0.1", "host=localhost,localhost sslmode=disable",
		"postgres://localhost:5432,example.org:5432/test",
		"postgres://localhost/test?host=example.org",
		"postgres://localhost/test?hostaddr=192.0.2.1",
		"postgres://localhost/test?servicefile=private",
		"postgres://user:private@localhost:bad/test",
	} {
		if err := ValidateDSN(dsn); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("unsafe or malformed DSN accepted or exposed")
		}
	}
}

func TestLedgerValidation(t *testing.T) {
	ctx := t.Context()
	for _, schema := range []string{"", "public", "information_schema", "pg_temp", "foo.bar", "a;b", strings.Repeat("a", 64)} {
		l := Ledger{Schema: schema}
		if err := l.Init(ctx); err == nil || !strings.Contains(err.Error(), "schema") {
			t.Fatal("expected schema rejection before connection")
		}
	}
	l := Ledger{Schema: "refund_test", DSN: "postgres://user:private@127.0.0.1/test?sslmode=disable"}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.Init(canceled); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private") {
		t.Fatal("cancellation lost or DSN exposed")
	}
}

func testPostgresLedger(t *testing.T) Ledger {
	t.Helper()
	dsn := os.Getenv("INFERNOSIM_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires a disposable local INFERNOSIM_TEST_POSTGRES_DSN")
	}
	ctx := t.Context()
	l := Ledger{DSN: dsn, Schema: "ledger_test_" + strings.ToLower(rand.Text())}
	if err := l.Init(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cfg, err := ledgerConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal("cleanup connection failed")
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{l.Schema}.Sanitize()+" CASCADE"); err != nil {
			t.Error("cleanup failed")
		}
	})
	return l
}

func TestPostgresLedger(t *testing.T) {
	l := testPostgresLedger(t)
	ctx := t.Context()
	const id = "refund-42"
	const cents = 1234
	check := func(want int) {
		t.Helper()
		if got, err := l.Observe(ctx, id, cents); err != nil || got != want {
			t.Fatalf("observed %d, want %d, error %v", got, want, err)
		}
	}
	abort := errors.New("abort before commit")
	err := l.Apply(ctx, id, cents, true, func() error {
		check(0)
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("missing abort: %v", err)
	}
	check(0)
	// Two concurrent redeliveries after rollback must share one claim.
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- l.Apply(ctx, id, cents, true, nil) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	check(1)
	if err := l.Init(ctx); err == nil {
		t.Fatal("schema collision accepted")
	}
	if err := l.Apply(ctx, id, cents+1, true, nil); err == nil {
		t.Fatal("same ID with conflicting amount accepted")
	}
	if err := l.Apply(ctx, id, cents, false, nil); err != nil {
		t.Fatal(err)
	}
	check(2)
	if _, err := l.Observe(ctx, id, cents+1); err == nil {
		t.Fatal("incorrect amount accepted")
	}
	if err := l.Apply(ctx, "other", cents, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Observe(ctx, id, cents); err == nil {
		t.Fatal("unexpected extra ID ignored")
	}
}
