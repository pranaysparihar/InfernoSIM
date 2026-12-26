package crashrecovery

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Ledger is one isolated refund experiment in a disposable local database.
// Keep the DSN out of reports, including on driver and connection errors.
type Ledger struct {
	DSN    string `json:"-"`
	Schema string
}

var ledgerSchema = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidateDSN checks the same connection policy used by every ledger operation.
func ValidateDSN(dsn string) error {
	_, err := ledgerConfig(dsn)
	return err
}

func ledgerConfig(dsn string) (*pgx.ConnConfig, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("PostgreSQL DSN required")
	}
	cfg, err := pgx.ParseConfigWithOptions(dsn, pgx.ParseConfigOptions{
		ParseConfigOptions: pgconn.ParseConfigOptions{
			ConnStringAllowedKeys: []string{"host", "port", "dbname", "user", "password", "sslmode", "connect_timeout", "application_name"},
		},
	})
	if err != nil {
		return nil, errors.New("invalid PostgreSQL DSN")
	}
	host := cfg.Host
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
		return nil, errors.New("PostgreSQL requires a loopback TCP host")
	}
	// pgx can produce two attempts for one host (sslmode=prefer or allow).
	// Permit only that TLS fallback and pin both attempts to a numeric address.
	for _, fb := range cfg.Fallbacks {
		if len(cfg.Fallbacks) > 1 || fb.Host != cfg.Host || fb.Port != cfg.Port || (fb.TLSConfig == nil) == (cfg.TLSConfig == nil) {
			return nil, errors.New("PostgreSQL requires a single host")
		}
		fb.Host = ip.String()
	}
	cfg.Host = ip.String()
	return cfg, nil
}

// Keep raw pgx errors private. Even malformed DSNs and server error details
// may contain credentials. Preserve cancellation for the caller.
func ledgerError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}

func (l Ledger) transaction(ctx context.Context, mode pgx.TxAccessMode, loss *commitReceiptLoss, run func(context.Context, pgx.Tx, string) error) error {
	if !ledgerSchema.MatchString(l.Schema) || strings.HasPrefix(l.Schema, "pg_") || l.Schema == "public" || l.Schema == "information_schema" {
		return errors.New("invalid PostgreSQL experiment schema")
	}
	cfg, err := ledgerConfig(l.DSN)
	if err != nil {
		return err
	}
	if loss != nil {
		if err := loss.install(cfg); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return ledgerError(ctx, "PostgreSQL connection failed")
	}
	defer conn.Close(ctx)
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return ledgerError(ctx, "PostgreSQL transaction start failed")
	}
	defer tx.Rollback(ctx)
	if err := run(ctx, tx, pgx.Identifier{l.Schema}.Sanitize()); err != nil {
		return err
	}
	if loss != nil {
		loss.armed.Store(true)
		err := tx.Commit(ctx)
		if ctx.Err() != nil || !errors.Is(err, errReceiptWithheld) {
			return ledgerError(ctx, "PostgreSQL COMMIT response loss not confirmed")
		}
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return ledgerError(ctx, "PostgreSQL commit unconfirmed")
	}
	return nil
}

// Init creates a fresh schema. An existing schema is never reused or cleared.
func (l Ledger) Init(ctx context.Context) error {
	return l.transaction(ctx, pgx.ReadWrite, nil, func(ctx context.Context, tx pgx.Tx, schema string) error {
		for _, stmt := range []string{
			"CREATE SCHEMA " + schema,
			"CREATE TABLE " + schema + ".processed_refunds (id text PRIMARY KEY, cents bigint NOT NULL)",
			"CREATE TABLE " + schema + ".refund_effects (id text NOT NULL, cents bigint NOT NULL)",
		} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return ledgerError(ctx, "cannot create fresh PostgreSQL experiment schema")
			}
		}
		return nil
	})
}

// Apply runs one delivery. The safe worker claims the business ID and writes
// the effect in the same transaction. The unsafe control skips the claim.
// beforeCommit is a synchronous crash barrier and must bound its own wait.
func (l Ledger) Apply(ctx context.Context, id string, cents int64, safe bool, beforeCommit func() error) error {
	return l.apply(ctx, id, cents, safe, beforeCommit, nil)
}

func (l Ledger) apply(ctx context.Context, id string, cents int64, safe bool, beforeCommit func() error, loss *commitReceiptLoss) error {
	if id == "" || cents <= 0 {
		return errors.New("refund requires an ID and positive cents")
	}
	return l.transaction(ctx, pgx.ReadWrite, loss, func(ctx context.Context, tx pgx.Tx, schema string) error {
		write := true
		if safe {
			tag, err := tx.Exec(ctx, "INSERT INTO "+schema+".processed_refunds (id,cents) VALUES ($1,$2) ON CONFLICT (id) DO NOTHING", id, cents)
			if err != nil {
				return ledgerError(ctx, "cannot claim refund ID")
			}
			write = tag.RowsAffected() == 1
			if !write {
				var original int64
				if err := tx.QueryRow(ctx, "SELECT cents FROM "+schema+".processed_refunds WHERE id=$1", id).Scan(&original); err != nil {
					return ledgerError(ctx, "cannot verify previous refund")
				}
				if original != cents {
					return errors.New("refund ID reused with a different amount")
				}
			}
		}
		if write {
			if _, err := tx.Exec(ctx, "INSERT INTO "+schema+".refund_effects (id,cents) VALUES ($1,$2)", id, cents); err != nil {
				return ledgerError(ctx, "cannot write refund effect")
			}
		}
		if beforeCommit != nil {
			return beforeCommit()
		}
		return nil
	})
}

// Observe reads the full effect table through a separate read-only connection.
// The worker's deduplication records are deliberately outside the verdict.
func (l Ledger) Observe(ctx context.Context, id string, cents int64) (int, error) {
	if id == "" || cents <= 0 {
		return 0, errors.New("refund requires an ID and positive cents")
	}
	var count int
	err := l.transaction(ctx, pgx.ReadOnly, nil, func(ctx context.Context, tx pgx.Tx, schema string) error {
		var unexpected int
		query := "SELECT count(*), count(*) FILTER (WHERE id IS DISTINCT FROM $1 OR cents IS DISTINCT FROM $2) FROM " + schema + ".refund_effects"
		if err := tx.QueryRow(ctx, query, id, cents).Scan(&count, &unexpected); err != nil {
			return ledgerError(ctx, "cannot observe refund effects")
		}
		if unexpected != 0 {
			return errors.New("unexpected refund ID or amount in destination")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
