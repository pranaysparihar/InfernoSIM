package crashrecovery

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ApplyLostReceipt runs the usual refund transaction on a dedicated plaintext
// loopback connection (sslmode=disable). Success means the server's COMMIT
// acknowledgement was consumed below pgx and the driver reported a failed
// commit. Call Observe separately to check the actual destination state.
func (l Ledger) ApplyLostReceipt(ctx context.Context, id string, cents int64, safe bool) error {
	return l.apply(ctx, id, cents, safe, nil, &commitReceiptLoss{})
}

var errReceiptWithheld = errors.New("PostgreSQL COMMIT acknowledgement withheld")

type commitReceiptLoss struct {
	net.Conn
	armed atomic.Bool
}

func (c *commitReceiptLoss) install(cfg *pgx.ConnConfig) error {
	if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
		return errors.New("PostgreSQL response loss requires sslmode=disable")
	}
	cfg.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
		c.Conn = conn
		return c, nil
	}
	return nil
}

// Only the next response after the explicit COMMIT is eligible. A PostgreSQL
// CommandComplete frame has type C, a big-endian length including the four
// length bytes, and a NUL-terminated tag. Reject any other frame or short read.
func (c *commitReceiptLoss) Read(p []byte) (int, error) {
	if !c.armed.Load() || len(p) == 0 {
		return c.Conn.Read(p)
	}
	defer c.Conn.Close()
	const complete = "C\x00\x00\x00\x0bCOMMIT\x00"
	var frame [len(complete)]byte
	if _, err := io.ReadFull(c.Conn, frame[:]); err != nil {
		return 0, err
	}
	if string(frame[:]) != complete {
		return 0, errors.New("unexpected PostgreSQL response at COMMIT")
	}
	return 0, errReceiptWithheld
}
