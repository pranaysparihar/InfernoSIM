package crashrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// The local service deliberately loses one receipt only after Apply returns
// from COMMIT. No HTTP client retries, redirects or ambient proxies are used.
type refundAPI struct {
	url            string
	server         *http.Server
	requests, lost atomic.Int32
}

func (a *refundAPI) counts() (int, int) { return int(a.requests.Load()), int(a.lost.Load()) }
func (a *refundAPI) close()             { _ = a.server.Close() }

func startRefundAPI(ctx context.Context, l Ledger, refund Refund, safe bool) (*refundAPI, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	expected, _ := json.Marshal(refund)
	api := &refundAPI{url: "http://" + listener.Addr().String() + "/refund"}
	api.server = &http.Server{ReadTimeout: 5 * time.Second, WriteTimeout: 35 * time.Second, MaxHeaderBytes: 8192, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if r.Method != "POST" || r.URL.Path != "/refund" || err != nil || !bytes.Equal(payload, expected) {
			http.Error(w, "unexpected refund", 400)
			return
		}
		n := api.requests.Add(1)
		if n > 2 || l.Apply(ctx, refund.ID, refund.Cents, safe, nil) != nil {
			http.Error(w, "refund failed", 500)
			return
		}
		if n == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				http.Error(w, "loss unavailable", 500)
				return
			}
			api.lost.Add(1)
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go api.server.Serve(listener)
	return api, nil
}

func postRefund(ctx context.Context, endpoint string, payload []byte) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{DisableKeepAlives: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return false, errors.New("refund API rejected request")
	}
	return false, nil
}
