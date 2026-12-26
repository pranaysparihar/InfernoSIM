package networklab

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	delay       = 350 * time.Millisecond
	callers     = 8
	retryBudget = 2
)

type destination struct {
	mu        sync.Mutex
	evidence  Evidence
	active    int
	receipts  map[string]bool
	firstWave chan struct{}
	restored  atomic.Bool
}

func (d *destination) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.evidence.Requests++
	d.active++
	d.evidence.PeakConcurrent = max(d.evidence.PeakConcurrent, d.active)
	if r.URL.Path == "/storm" && d.evidence.Requests == callers {
		close(d.firstWave)
	}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.active--
		d.mu.Unlock()
	}()

	switch r.URL.Path {
	case "/slow":
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	case "/storm":
		// Hold the initial wave until all eight requests arrive. This
		// exercises a real burst independently of goroutine scheduling.
		select {
		case <-d.firstWave:
		case <-r.Context().Done():
			return
		}
		fallthrough
	case "/primary":
		if !d.restored.Load() {
			d.mu.Lock()
			d.evidence.Unavailable++
			d.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	case "/replica":
		// A separate healthy route remains available throughout the outage.
	case "/refund":
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		d.receipts[key] = true
		d.evidence.Effects = len(d.receipts)
		first := d.evidence.Requests == 1
		d.mu.Unlock()
		if first {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			d.mu.Lock()
			d.evidence.LostResponses++
			d.mu.Unlock()
			_ = conn.Close()
			return
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type trial struct {
	url          string
	transport    http.Transport
	destination  *destination
	acknowledged atomic.Int32
	timeouts     int
	skipped      int
}

func (s scenario) control(ctx context.Context, safe bool) Evidence {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return Evidence{Status: "invalid", Reason: ctx.Err().Error()}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return Evidence{Status: "invalid", Reason: "loopback listener unavailable"}
	}
	dest := &destination{receipts: make(map[string]bool), firstWave: make(chan struct{})}
	server := http.Server{Handler: dest, ReadTimeout: 2 * time.Second, WriteTimeout: 5 * time.Second}
	go server.Serve(listener)
	defer server.Close()
	t := &trial{
		url: "http://" + listener.Addr().String(), destination: dest,
		transport: http.Transport{DisableKeepAlives: true},
	}
	start := time.Now()
	err = s.run(ctx, t, safe)
	elapsed := time.Since(start)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	// Wait for any handler whose client timed out before observing state.
	drain, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if shutdownErr := server.Shutdown(drain); shutdownErr != nil {
		err = errors.New("HTTP handlers failed to drain")
	}
	dest.mu.Lock()
	e := dest.evidence
	dest.mu.Unlock()
	e.ElapsedMS = elapsed.Milliseconds()
	e.Acknowledged = int(t.acknowledged.Load())
	e.Timeouts = t.timeouts
	e.ShortCircuited = t.skipped
	e.evaluate(s.id, err)
	return e
}

// RoundTrip avoids automatic redirects. Fresh connections and a nil proxy
// keep retries under the reference client's control on the local listener.
func (t *trial) post(ctx context.Context, path, key string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url+path, nil)
	if err != nil {
		return 0, err
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		t.acknowledged.Add(1)
	case http.StatusServiceUnavailable:
	default:
		return 0, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
