// Package crashrecovery exercises a real worker at the transaction and
// acknowledgement boundaries of a disposable, loopback-only refund lab.
package crashrecovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"infernosim/pkg/reporting"
)

const (
	EarlyAck       = "after-offset-commit"
	NoCrash        = "none"
	BeforeCommit   = "before-db-commit"
	AfterCommit    = "after-db-commit"
	LostResponse   = "lost-http-response"
	LostDBResponse = "lost-db-response"
)

type Options struct {
	BrokerAddress string
	DSN           string
	Mode          string
	Crash         string
	Timeout       time.Duration
}

type Refund struct {
	ID    string `json:"id"`
	Cents int64  `json:"cents"`
}

type Attempt struct {
	Number    int    `json:"attempt"`
	Offset    int64  `json:"delivery_offset"`
	Boundary  string `json:"boundary"`
	Killed    bool   `json:"killed"`
	Effects   int    `json:"durable_effects"`
	Committed int64  `json:"committed_offset"`
}

type Report struct {
	Version       int       `json:"version"`
	RunID         string    `json:"run_id"`
	Mode          string    `json:"mode"`
	Crash         string    `json:"crash"`
	Status        string    `json:"status"`
	Failure       string    `json:"failure,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	Offset        int64     `json:"seed_offset"`
	Committed     int64     `json:"committed_offset"`
	Effects       int       `json:"effects"`
	Redelivered   bool      `json:"redelivered"`
	HTTPRequests  int       `json:"http_requests,omitempty"`
	LostResponses int       `json:"lost_responses,omitempty"`
	Attempts      []Attempt `json:"attempts"`
}

func validCrash(s string) bool {
	switch s {
	case NoCrash, BeforeCommit, AfterCommit, LostResponse, LostDBResponse, EarlyAck:
		return true
	}
	return false
}

func (r Report) ExitCode() int {
	switch r.Status {
	case "passed":
		return 0
	case "failed":
		return 1
	default:
		return 2
	}
}

// Timeline presents only observed checkpoints, database effects and offsets.
func (r Report) Timeline() []string {
	var events []string
	for _, a := range r.Attempts {
		verb := "completed"
		if a.Killed {
			verb = "killed"
		}
		events = append(events, fmt.Sprintf("Attempt %d received offset %d, %s at %s, refunds %d, group offset %d", a.Number, a.Offset, verb, a.Boundary, a.Effects, a.Committed))
	}
	if r.Failure == "missing_refund" && r.Crash == EarlyAck {
		events = append(events, "The consumer advanced past the refund before PostgreSQL committed. The replacement received only the sentinel.")
	} else if r.Failure == "duplicate_refund" && len(r.Attempts) == 2 && r.Attempts[0].Effects == 1 && r.Effects == 2 {
		events = append(events, "The original refund survived the crash. Processing the same delivery again wrote a second refund.")
	}
	return events
}

func (r Report) Summary() string {
	return strings.Join(append([]string{r.outcome()}, r.Timeline()...), " → ")
}

func (r Report) outcome() string {
	msg := fmt.Sprintf("%s/%s %s: %d durable refund(s), redelivered=%t, committed offset=%d", r.Mode, r.Crash, r.Status, r.Effects, r.Redelivered, r.Committed)
	if r.Reason != "" {
		return msg + " (" + r.Reason + ")"
	}
	if r.Failure != "" {
		return msg + " (" + r.Failure + ")"
	}
	return msg
}

// Write writes to a newly reserved private directory owned by the caller.
func (r Report) Write(dir string) error {
	data, err := json.MarshalIndent(struct {
		Report
		Timeline []string `json:"timeline"`
		CaseID   string   `json:"case_id"`
	}{r, r.Timeline(), r.Mode + "-" + r.Crash}, "", "  ")
	if err != nil {
		return err
	}
	if err := reporting.WritePrivateFile(filepath.Join(dir, "recovery.json"), append(data, '\n')); err != nil {
		return err
	}
	result := reporting.Result{Category: "infra-recovery", Summary: r.Summary(), Outcome: r.Status,
		Cases: []reporting.Case{{ID: "refund-once", Name: r.Mode + "-" + r.Crash, Passed: r.Status == "passed", Message: r.Summary()}}}
	if r.Status != "passed" {
		rule := r.Failure
		if rule == "" {
			rule = "invalid_experiment"
		}
		result.Outcome = "FAIL_" + rule
		result.Findings = []reporting.Finding{{RuleID: rule, Level: "error", Title: rule, Message: r.Summary()}}
	}
	_, err = reporting.WriteFormats(dir, []string{"junit", "sarif", "html"}, result)
	return err
}

func (r *Report) invalid(reason string) {
	r.Status, r.Reason, r.Failure = "invalid", reason, ""
}

// evaluate requires observed effects and actual broker progress. The specified
// worker mode is deliberately absent from the verdict.
func (r *Report) evaluate() {
	crashed := r.Crash != NoCrash
	wantAttempts := 1
	if crashed {
		wantAttempts++
	}
	if !validCrash(r.Crash) || r.Offset != 0 || len(r.Attempts) != wantAttempts {
		r.invalid("incomplete delivery history")
		return
	}
	if r.Crash == EarlyAck {
		first, probe := r.Attempts[0], r.Attempts[1]
		if !first.Killed || first.Number != 1 || first.Boundary != EarlyAck || first.Offset != 0 || first.Committed != 1 || first.Effects < 0 || first.Effects > 1 ||
			probe.Killed || probe.Number != 2 || probe.Boundary != "sentinel-acknowledged" || probe.Offset != 1 || probe.Committed != 2 || probe.Effects != first.Effects {
			r.invalid("missing proof that the replacement skipped the acknowledged refund")
			return
		}
		r.Effects, r.Committed, r.Redelivered = probe.Effects, probe.Committed, false
		r.Status, r.Failure, r.Reason = "passed", "", ""
		if probe.Effects == 0 {
			r.Status, r.Failure = "failed", "missing_refund"
		}
		return
	}
	if crashed {
		first := r.Attempts[0]
		if !first.Killed || first.Number != 1 || first.Boundary != r.Crash || first.Offset != r.Offset || first.Committed != -1 || first.Effects != expectedAfterKill(r.Crash) {
			r.invalid("crash boundary lacks independent evidence")
			return
		}
	}
	last := r.Attempts[len(r.Attempts)-1]
	if last.Number != len(r.Attempts) || last.Offset != r.Offset || last.Boundary != "acknowledged" || last.Killed || last.Committed != r.Offset+1 {
		r.invalid("final delivery or offset was not confirmed")
		return
	}
	if r.Crash == LostResponse && (r.HTTPRequests != 2 || r.LostResponses != 1) {
		r.invalid("lost HTTP receipt was not exercised once")
		return
	}
	r.Effects, r.Committed, r.Redelivered = last.Effects, last.Committed, crashed
	r.Status, r.Reason, r.Failure = "passed", "", ""
	if r.Effects != 1 {
		r.Status, r.Failure = "failed", "duplicate_refund"
		if r.Effects == 0 {
			r.Failure = "missing_refund"
		}
	}
}

func expectedAfterKill(crash string) int {
	if crash == BeforeCommit {
		return 0
	}
	return 1
}

// Verified checks a saved verdict against the observed history, including the
// broker offset and the database contents on both sides of the restart.
func (r Report) Verified() bool {
	original := r
	r.evaluate()
	return r.Status != "invalid" && r.Status == original.Status && r.Failure == original.Failure && r.Effects == original.Effects && r.Committed == original.Committed && r.Redelivered == original.Redelivered && original.Reason == ""
}

// Run provisions a fresh schema/topic/group and starts only this executable's
// worker. No captured commands or external process IDs are accepted.
func Run(ctx context.Context, opts Options) (r Report) {
	r = Report{Version: 1, Status: "invalid", Committed: -1, Offset: -1}
	if (opts.Mode != "safe" && opts.Mode != "unsafe") || !validCrash(opts.Crash) || opts.Timeout <= 0 || opts.Timeout > 5*time.Minute {
		r.invalid("expected safe or unsafe mode, a supported crash and timeout in (0,5m]")
		return
	}
	r.Mode, r.Crash = opts.Mode, opts.Crash
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			r.invalid("experiment cancelled or timed out")
		}
	}()
	var id [12]byte
	rand.Read(id[:])
	r.RunID = "infra_" + hex.EncodeToString(id[:])
	b := Broker{Address: opts.BrokerAddress, Topic: r.RunID, Group: r.RunID}
	l := Ledger{DSN: opts.DSN, Schema: r.RunID}
	if err := b.Validate(); err != nil {
		r.invalid(err.Error())
		return
	}
	cfg, err := ledgerConfig(l.DSN)
	if err == nil && opts.Crash == LostDBResponse {
		err = (&commitReceiptLoss{}).install(cfg)
	}
	if err != nil {
		r.invalid(err.Error())
		return
	}
	if err := l.Init(ctx); err != nil {
		r.invalid(err.Error())
		return
	}
	refund := Refund{ID: r.RunID, Cents: 2500}
	payload, _ := json.Marshal(refund)
	if r.Offset, err = b.Seed(ctx, payload); err != nil || r.Offset != 0 {
		r.invalid("failed to seed a fresh Kafka partition")
		return
	}
	setup := workerConfig{Broker: b, Refund: refund, Safe: opts.Mode == "safe", Crash: r.Crash}
	if r.Crash == LostResponse {
		api, err := startRefundAPI(ctx, l, refund, setup.Safe)
		if err != nil {
			r.invalid("cannot start local refund API")
			return
		}
		defer api.close()
		setup.Endpoint = api.url
		return runAttempts(ctx, r, setup, l, api)
	}
	return runAttempts(ctx, r, setup, l, nil)
}

func runAttempts(ctx context.Context, r Report, setup workerConfig, l Ledger, api *refundAPI) Report {
	for n := 1; n <= 2; n++ {
		attempt, err := executeWorker(ctx, setup, l.DSN)
		if err != nil {
			r.invalid(err.Error())
			return r
		}
		attempt.Number = n
		attempt.Effects, err = l.Observe(ctx, setup.Refund.ID, setup.Refund.Cents)
		if err != nil {
			r.invalid("PostgreSQL independent observation failed")
			return r
		}
		attempt.Committed, err = setup.Broker.Committed(ctx)
		if err != nil {
			r.invalid("Kafka group observation failed")
			return r
		}
		r.Attempts = append(r.Attempts, attempt)
		r.Effects, r.Committed = attempt.Effects, attempt.Committed
		if api != nil {
			r.HTTPRequests, r.LostResponses = api.counts()
		}
		if setup.Crash == EarlyAck {
			if !attempt.Killed || attempt.Committed != 1 || attempt.Offset != 0 {
				r.invalid("refund offset was not committed before the crash")
				return r
			}
			if err := setup.Broker.ProbeNext(ctx); err != nil {
				r.invalid("replacement did not consume the sentinel at offset 1")
				return r
			}
			effects, err := l.Observe(ctx, setup.Refund.ID, setup.Refund.Cents)
			if err != nil {
				r.invalid("post-probe observation failed")
				return r
			}
			committed, err := setup.Broker.Committed(ctx)
			if err != nil {
				r.invalid("post-probe group observation failed")
				return r
			}
			r.Attempts = append(r.Attempts, Attempt{Number: 2, Boundary: "sentinel-acknowledged", Offset: 1, Effects: effects, Committed: committed})
			break
		}
		if setup.Crash == NoCrash {
			break
		}
		if !attempt.Killed || attempt.Committed != -1 || attempt.Offset != r.Offset || attempt.Effects != expectedAfterKill(r.Crash) {
			r.invalid("unexpected state at crash, refusing to restart")
			return r
		}
		setup.Crash = NoCrash
	}
	r.evaluate()
	return r
}

// ReserveReportDir prevents overwriting proof or mixing separate experiments.
func ReserveReportDir(dir string) error {
	if dir == "" {
		return errors.New("a new report directory is required")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	return os.Mkdir(dir, 0700)
}
