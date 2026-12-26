package networklab

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestLoopbackControls(t *testing.T) {
	// A proxy from the environment must never see the lab's requests.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	report := Run(t.Context())
	if report.Status != "passed" || len(report.Cases) != 6 {
		t.Fatalf("unexpected result: %+v", report)
	}
	expected := map[string][2]int{
		"latency": {1, 1}, "partial-outage": {2, 2}, "retry-storm": {10, 24},
		"circuit-breaker": {4, 7}, "response-loss": {2, 2}, "bounded-retries": {3, 9},
	}
	proof, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range report.Cases {
		if summary, err := Observation(proof, c.ID); err != nil || summary != c.Summary() {
			t.Fatalf("rechecked %s: %q, %v", c.ID, summary, err)
		}
		if c.Status != "passed" || c.Safe.Status != "passed" || c.Unsafe.Status != "failed" {
			t.Fatalf("controls did not discriminate: %+v", c)
		}
		if got := [2]int{c.Safe.Requests, c.Unsafe.Requests}; got != expected[c.ID] {
			t.Errorf("%s requests = %v, want %v", c.ID, got, expected[c.ID])
		}
		delete(expected, c.ID)
		switch c.ID {
		case "latency":
			if c.Safe.Timeouts != 1 || c.Unsafe.Acknowledged != 1 || c.Unsafe.ElapsedMS < 350 {
				t.Errorf("deadline evidence: %+v", c)
			}
		case "partial-outage":
			if c.Safe.Unavailable != 1 || c.Safe.Acknowledged != 1 || c.Unsafe.Unavailable != 2 {
				t.Errorf("outage evidence: %+v", c)
			}
		case "retry-storm":
			if c.Safe.PeakConcurrent != 8 || c.Unsafe.PeakConcurrent != 8 {
				t.Errorf("missing synchronized burst: %+v", c)
			}
		case "circuit-breaker":
			if c.Safe.ShortCircuited != 3 || c.Unsafe.ShortCircuited != 0 || c.Safe.Acknowledged != 2 {
				t.Errorf("breaker evidence: %+v", c)
			}
		case "response-loss":
			if c.Safe.Effects != 1 || c.Unsafe.Effects != 2 || c.Safe.LostResponses != 1 || c.Unsafe.LostResponses != 1 {
				t.Errorf("refund evidence: %+v", c)
			}
		}
	}
	if len(expected) != 0 {
		t.Fatalf("missing scenarios: %v", expected)
	}
	checkReports(t, report, 0)
}

func TestObservationRejectsTampering(t *testing.T) {
	pair := Case{ID: "response-loss", Assertion: "Commit exactly one refund despite losing the first receipt", Status: "passed",
		Safe:   Evidence{Status: "passed", Requests: 2, PeakConcurrent: 1, LostResponses: 1, Effects: 1, Acknowledged: 1},
		Unsafe: Evidence{Status: "failed", Requests: 2, PeakConcurrent: 1, LostResponses: 1, Effects: 2, Acknowledged: 1}}
	mixed, err := json.Marshal(Report{Version: 1, Status: "failed", Cases: []Case{
		pair, {ID: "latency", Status: "failed"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Observation(mixed, pair.ID); err != nil || got != pair.Summary() {
		t.Fatalf("failed sibling hid measured outcome: %q, %v", got, err)
	}
	overlap := pair
	overlap.Safe.PeakConcurrent = 2
	overlap.Unsafe.PeakConcurrent = 2
	data, err := json.Marshal(Report{Version: 1, Status: "passed", Cases: []Case{overlap}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Observation(data, overlap.ID); err != nil || got != overlap.Summary() {
		t.Fatalf("rejected retry overlapping receipt cleanup: %v", err)
	}
	for _, mutate := range []func(*Report){
		func(r *Report) { r.Cases[0].Safe.PeakConcurrent = 0 },
		func(r *Report) { r.Cases[0].Unsafe.PeakConcurrent = 3 },
		func(r *Report) { r.Version++ },
		func(r *Report) { r.Cases = append(r.Cases, pair) },
		func(r *Report) { r.Cases[0].Status = "failed" },
		func(r *Report) { r.Cases[0].Assertion = "<script>" },
		func(r *Report) { r.Cases[0].Safe.Reason = "<script>" },
		func(r *Report) { r.Cases[0].Safe.Effects = 2 },
		func(r *Report) { r.Cases[0].Unsafe.Effects = 1 },
		func(r *Report) { r.Cases[0].Unsafe.Effects = 3 },
		func(r *Report) { r.Cases[0].Unsafe.LostResponses = 0 },
		func(r *Report) { r.Cases[0].Unsafe.Status = "passed" },
		func(r *Report) { r.Cases[0].Unsafe.ElapsedMS = -1 },
	} {
		r := Report{Version: 1, Status: "passed", Cases: []Case{pair}}
		mutate(&r)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Observation(data, pair.ID); err == nil || got != "" {
			t.Fatalf("accepted modified evidence: %s", data)
		}
	}
}

func TestInterruptedRunIsInvalid(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	report := Run(ctx)
	if report.Status != "invalid" || len(report.Cases) != 6 {
		t.Fatalf("interrupted run: %+v", report)
	}
	for _, c := range report.Cases {
		if c.Status != "invalid" || c.Safe.Requests != 0 || c.Unsafe.Requests != 0 {
			t.Fatalf("unexpected case after cancellation: %+v", c)
		}
	}
	checkReports(t, report, 6)
}

func TestPairedVerdictRequiresObservedFailure(t *testing.T) {
	safe := Evidence{Requests: 2, LostResponses: 1, Effects: 1, Acknowledged: 1}
	safe.evaluate("response-loss", nil)
	c := Case{ID: "response-loss", Safe: safe, Unsafe: safe}
	if got := c.verdict(); got != "failed" {
		t.Fatalf("two passing clients produced %s", got)
	}
	c.Unsafe = Evidence{Requests: 2, Effects: 2, Acknowledged: 1}
	c.Unsafe.evaluate("response-loss", nil)
	if got := c.verdict(); got != "invalid" {
		t.Fatalf("missing loss produced %s", got)
	}
	c.Unsafe.LostResponses = 1
	c.Unsafe.evaluate("response-loss", context.DeadlineExceeded)
	if got := c.verdict(); got != "invalid" {
		t.Fatalf("unexpected timeout produced %s", got)
	}
}

func checkReports(t *testing.T, report Report, failures int) {
	t.Helper()
	dir := t.TempDir()
	if err := report.Write(dir); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		t.Helper()
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Errorf("permissions for %s = %v", name, info.Mode())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var saved Report
	if err := json.Unmarshal(read("network.json"), &saved); err != nil || !reflect.DeepEqual(saved, report) {
		t.Fatalf("JSON evidence mismatch: %+v, %v", saved, err)
	}
	var suite struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	if err := xml.Unmarshal(read("infernosim-report.junit.xml"), &suite); err != nil || suite.Tests != 6 || suite.Failures != failures {
		t.Fatalf("JUnit suite = %+v, %v", suite, err)
	}
	if !json.Valid(read("infernosim-report.sarif")) || len(read("infernosim-report.html")) == 0 {
		t.Fatal("missing network reports")
	}
}
