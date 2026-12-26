package crashrecovery

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestCommitReceiptLoss(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		withheld    bool
	}{
		{"commit", "C\x00\x00\x00\x0bCOMMIT\x00", true},
		{"truncated", "C\x00\x00\x00\x0bCOMMIT", false},
		{"length", "C\x00\x00\x00\x0cCOMMIT\x00", false},
		{"rollback", "C\x00\x00\x00\x0dROLLBACK\x00", false},
		{"wrong type", "E\x00\x00\x00\x0bCOMMIT\x00", false},
		{"closed", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(3 * time.Second))
			go func() {
				defer server.Close()
				server.Write([]byte("prior"))
				for _, b := range []byte(tc.frame) {
					if _, err := server.Write([]byte{b}); err != nil {
						return
					}
				}
			}()
			c := &commitReceiptLoss{Conn: client}
			var buf [5]byte
			if _, err := io.ReadFull(c, buf[:]); err != nil || string(buf[:]) != "prior" {
				t.Fatal("intercepted a reply before COMMIT")
			}
			c.armed.Store(true)
			n, err := c.Read(buf[:])
			if n != 0 || err == nil || errors.Is(err, errReceiptWithheld) != tc.withheld {
				t.Fatalf("unexpected result: %d bytes, %v", n, err)
			}
		})
	}
}

func TestCommitReceiptLossRejectsTLS(t *testing.T) {
	for _, mode := range []string{"allow", "prefer", "require"} {
		l := Ledger{Schema: "lab", DSN: "host=localhost sslmode=" + mode}
		err := l.ApplyLostReceipt(t.Context(), "refund", 100, true)
		if err == nil || !strings.Contains(err.Error(), "sslmode=disable") {
			t.Fatal("expected TLS rejection before connecting")
		}
	}
}

func TestPostgresLostReceipt(t *testing.T) {
	for _, mode := range []string{"safe", "unsafe"} {
		t.Run(mode, func(t *testing.T) {
			l := testPostgresLedger(t)
			cfg, err := ledgerConfig(l.DSN)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
				t.Skip("requires sslmode=disable for the receipt-loss control")
			}
			ctx := t.Context()
			safe := mode == "safe"
			if err := l.ApplyLostReceipt(ctx, "refund", 100, safe); err != nil {
				t.Fatal(err)
			}
			if count, err := l.Observe(ctx, "refund", 100); err != nil || count != 1 {
				t.Fatalf("after loss: %d effects, %v", count, err)
			}
			if err := l.Apply(ctx, "refund", 100, safe, nil); err != nil {
				t.Fatal(err)
			}
			want := 2
			if safe {
				want = 1
			}
			if count, err := l.Observe(ctx, "refund", 100); err != nil || count != want {
				t.Fatalf("after redelivery: %d effects, %v", count, err)
			}
		})
	}
}
