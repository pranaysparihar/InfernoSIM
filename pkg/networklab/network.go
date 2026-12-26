// Package networklab runs paired reference clients against faulting loopback
// HTTP services. Each control gets its own listener and destination state.
package networklab

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"infernosim/pkg/reporting"
)

type Report struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	Cases   []Case `json:"cases"`
}

type Case struct {
	ID        string   `json:"id"`
	Assertion string   `json:"assertion"`
	Status    string   `json:"status"`
	Safe      Evidence `json:"safe"`
	Unsafe    Evidence `json:"unsafe"`
}

// Evidence separates what the server observed from the client's decisions.
type Evidence struct {
	Status         string `json:"status"`
	Reason         string `json:"reason,omitempty"`
	ElapsedMS      int64  `json:"elapsed_ms"`
	Requests       int    `json:"requests"`
	Unavailable    int    `json:"http_503"`
	PeakConcurrent int    `json:"peak_concurrent"`
	LostResponses  int    `json:"lost_responses,omitempty"`
	Effects        int    `json:"effects,omitempty"`
	Acknowledged   int    `json:"acknowledged"`
	Timeouts       int    `json:"timeouts,omitempty"`
	ShortCircuited int    `json:"short_circuited,omitempty"`
}

type scenario struct {
	id, assertion string
	run           func(context.Context, *trial, bool) error
}

var scenarios = []scenario{
	{"latency", "Enforce a 150 ms deadline on a 350 ms response", latency},
	{"partial-outage", "Complete the request through the healthy replica", partialOutage},
	{"retry-storm", "Share two retries across eight simultaneous callers", retryStorm},
	{"circuit-breaker", "After two failures, skip three calls and resume on recovery", circuitBreaker},
	{"response-loss", "Commit exactly one refund despite losing the first receipt", responseLoss},
	{"bounded-retries", "Spend at most three total attempts across both retry layers", boundedRetries},
}

// The same check applies to both clients. Missing fault evidence, unexpected
// transport errors and an interrupted run cannot establish an unsafe outcome.
func (e *Evidence) evaluate(id string, err error) {
	e.Status, e.Reason = "invalid", ""
	if err != nil {
		e.Reason = err.Error()
		return
	}
	var exercised, pass bool
	switch id {
	case "latency":
		exercised = e.Requests == 1 && e.Acknowledged+e.Timeouts == 1 &&
			(e.Timeouts == 1 || e.ElapsedMS >= delay.Milliseconds())
		pass = e.Timeouts == 1
	case "partial-outage":
		exercised = e.Requests == 2 && e.Unavailable >= 1 && e.Acknowledged+e.Unavailable == 2
		pass = e.Acknowledged == 1
	case "retry-storm":
		exercised = e.PeakConcurrent == callers && e.Requests == e.Unavailable && e.Requests > callers
		pass = e.Requests <= callers+retryBudget
	case "circuit-breaker":
		exercised = e.Unavailable >= 2 && e.Requests+e.ShortCircuited == 7 && e.Acknowledged == 2
		pass = e.Unavailable == 2 && e.ShortCircuited == 3
	case "response-loss":
		exercised = e.Requests == 2 && e.LostResponses == 1 && e.Acknowledged == 1 && e.Effects >= 1
		pass = e.Effects == 1
	case "bounded-retries":
		exercised = e.Requests == e.Unavailable && e.Requests > 1
		pass = e.Requests <= 3
	}
	switch {
	case !exercised:
		e.Reason = "missing fault or recovery evidence"
	case !pass:
		e.Status = "failed"
	default:
		e.Status = "passed"
	}
}

func (c Case) verdict() string {
	if c.Safe.Status == "invalid" || c.Unsafe.Status == "invalid" {
		return "invalid"
	}
	if c.Safe.Status != "passed" || c.Unsafe.Status != "failed" {
		return "failed"
	}
	return "passed"
}

// Summary shows the measured outcome that distinguishes the two clients.
func (c Case) Summary() string {
	describe := func(e Evidence) string {
		if e.Reason != "" {
			return e.Reason
		}
		switch c.ID {
		case "latency":
			return fmt.Sprintf("%d ms, timeouts %d", e.ElapsedMS, e.Timeouts)
		case "partial-outage":
			return fmt.Sprintf("acknowledged %d of %d", e.Acknowledged, e.Requests)
		case "circuit-breaker":
			return fmt.Sprintf("skipped %d, recovered %d", e.ShortCircuited, e.Acknowledged)
		case "response-loss":
			return fmt.Sprintf("refunds %d", e.Effects)
		default:
			return fmt.Sprintf("requests %d", e.Requests)
		}
	}
	return fmt.Sprintf("%s %s | safe %s (%s) | unsafe %s (%s)",
		c.ID, c.Status, c.Safe.Status, describe(c.Safe), c.Unsafe.Status, describe(c.Unsafe))
}

// Observation rebuilds a passed pair from the recorded measurements. A
// different pair may have failed, so the top-level verdict alone is insufficient.
func Observation(data []byte, id string) (string, error) {
	invalid := fmt.Errorf("missing or inconsistent network evidence")
	var report Report
	if json.Unmarshal(data, &report) != nil || report.Version != 1 {
		return "", invalid
	}
	var pair Case
	for _, c := range report.Cases {
		if c.ID == id {
			if pair.ID != "" {
				return "", invalid
			}
			pair = c
		}
	}
	if pair.Status != "passed" {
		return "", invalid
	}
	for _, s := range scenarios {
		if s.id != id || pair.Assertion != s.assertion {
			continue
		}
		for _, e := range []*Evidence{&pair.Safe, &pair.Unsafe} {
			original := *e
			e.evaluate(s.id, nil)
			if *e != original || !e.consistent(s.id) {
				return "", invalid
			}
		}
		if pair.verdict() != "passed" {
			return "", invalid
		}
		return pair.Summary(), nil
	}
	return "", invalid
}

func (e Evidence) consistent(id string) bool {
	if e.ElapsedMS < 0 || e.Requests <= 0 || e.Requests > callers*(1+retryBudget) {
		return false
	}
	for _, n := range []int{e.Unavailable, e.Acknowledged, e.Timeouts, e.LostResponses, e.Effects} {
		if n < 0 || n > e.Requests {
			return false
		}
	}
	if e.Requests != e.Unavailable+e.Acknowledged+e.Timeouts+e.LostResponses {
		return false
	}
	if id != "response-loss" && (e.LostResponses != 0 || e.Effects != 0) ||
		id != "latency" && e.Timeouts != 0 ||
		id != "circuit-breaker" && e.ShortCircuited != 0 {
		return false
	}
	if id == "retry-storm" {
		return e.PeakConcurrent == callers && (e.Requests == callers+retryBudget || e.Requests == callers*(1+retryBudget))
	}
	if id == "response-loss" {
		// Closing the hijacked connection wakes the client before the first
		// handler necessarily runs its deferred active-count decrement. The
		// retry may therefore overlap handler cleanup, even for a serial client.
		return e.Requests == 2 && e.PeakConcurrent >= 1 && e.PeakConcurrent <= e.Requests
	}
	if id == "bounded-retries" && e.Requests != 3 && e.Requests != 9 {
		return false
	}
	return e.PeakConcurrent == 1 && (e.ShortCircuited == 0 || e.ShortCircuited == 3)
}

// Run confirms both the expected safe outcome and a witnessed violation in
// the unsafe control for each scenario. No external endpoints are accepted.
func Run(ctx context.Context) Report {
	report := Report{Version: 1, Status: "passed"}
	for _, s := range scenarios {
		c := Case{ID: s.id, Assertion: s.assertion}
		c.Safe = s.control(ctx, true)
		c.Unsafe = s.control(ctx, false)
		c.Status = c.verdict()
		report.Cases = append(report.Cases, c)
		if c.Status == "invalid" || report.Status == "passed" {
			report.Status = c.Status
		}
	}
	return report
}

// Write emits a paired verdict per case, keeping the expected unsafe
// violations visible in the proof without marking them as CI regressions.
func (r Report) Write(dir string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := reporting.WritePrivateFile(filepath.Join(dir, "network.json"), append(data, '\n')); err != nil {
		return err
	}
	result := reporting.Result{Category: "infra-network", Outcome: r.Status,
		Summary: fmt.Sprintf("Network controls %s across %d scenarios", r.Status, len(r.Cases))}
	for _, c := range r.Cases {
		msg := c.Assertion + ". " + c.Summary()
		result.Cases = append(result.Cases, reporting.Case{
			ID: c.ID, Name: "paired-controls", Category: "network", Passed: c.Status == "passed",
			Duration: (time.Duration(c.Safe.ElapsedMS+c.Unsafe.ElapsedMS) * time.Millisecond).String(),
			Message:  msg,
		})
		if c.Status != "passed" {
			result.Findings = append(result.Findings, reporting.Finding{
				RuleID: c.ID, Level: "error", Title: c.Status, Message: msg,
			})
		}
	}
	_, err = reporting.WriteFormats(dir, []string{"junit", "sarif", "html"}, result)
	return err
}
