package crashrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRecoveryRequiresIndependentEvidence(t *testing.T) {
	good := func() Report {
		return Report{Mode: "safe", Crash: AfterCommit, Attempts: []Attempt{
			{Number: 1, Boundary: AfterCommit, Killed: true, Effects: 1, Committed: -1},
			{Number: 2, Boundary: "acknowledged", Effects: 1, Committed: 1},
		}}
	}
	for _, test := range []struct {
		name    string
		modify  func(r *Report)
		exit    int
		failure string
	}{
		{"safe", func(*Report) {}, 0, ""},
		{"mode cannot decide verdict", func(r *Report) { r.Mode = "unsafe" }, 0, ""},
		{"duplicate", func(r *Report) { r.Attempts[1].Effects = 2 }, 1, "duplicate_refund"},
		{"missing", func(r *Report) { r.Attempts[1].Effects = 0 }, 1, "missing_refund"},
		{"early commit", func(r *Report) { r.Attempts[0].Committed = 1 }, 2, ""},
		{"lost redelivery", func(r *Report) { r.Attempts = r.Attempts[:1] }, 2, ""},
		{"different delivery", func(r *Report) { r.Attempts[1].Offset = 1 }, 2, ""},
		{"unacknowledged", func(r *Report) { r.Attempts[1].Committed = -1 }, 2, ""},
		{"unexercised kill", func(r *Report) { r.Attempts[0].Killed = false }, 2, ""},
		{"unobserved commit", func(r *Report) { r.Attempts[0].Effects = 0 }, 2, ""},
		{"rollback", func(r *Report) {
			r.Crash = BeforeCommit
			r.Attempts[0].Boundary = BeforeCommit
			r.Attempts[0].Effects = 0
		}, 0, ""},
		{"wrong receipt count", func(r *Report) { r.Crash = LostResponse; r.Attempts[0].Boundary = LostResponse; r.HTTPRequests = 2 }, 2, ""},
		{"committed lost receipt", func(r *Report) {
			r.Crash = LostResponse
			r.Attempts[0].Boundary = LostResponse
			r.HTTPRequests = 2
			r.LostResponses = 1
		}, 0, ""},
		{"unexpected extra attempt", func(r *Report) { r.Crash = NoCrash }, 2, ""},
		{"baseline", func(r *Report) { r.Crash = NoCrash; r.Attempts = r.Attempts[1:]; r.Attempts[0].Number = 1 }, 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := good()
			test.modify(&r)
			r.evaluate()
			if r.ExitCode() != test.exit || r.Failure != test.failure || (r.ExitCode() == 0 && (r.Redelivered != (r.Crash != NoCrash))) {
				t.Fatalf("unexpected verdict: %+v", r)
			}
		})
	}
}

func TestRecoveryInvalidKeepsSecretsOutOfReports(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	if err := ReserveReportDir(dir); err != nil {
		t.Fatal(err)
	}
	if ReserveReportDir(dir) == nil {
		t.Fatal("overwrote existing report")
	}
	r := Run(t.Context(), Options{DSN: "postgres://user:PRIVATE@remote.test/db", BrokerAddress: "127.0.0.1:9092", Mode: "safe", Crash: NoCrash, Timeout: time.Second})
	if r.ExitCode() != 2 || r.Reason == "" {
		t.Fatalf("expected invalid: %+v", r)
	}
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"recovery.json", "infernosim-report.junit.xml", "infernosim-report.sarif", "infernosim-report.html"} {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 || bytes.Contains(data, []byte("PRIVATE")) {
			t.Fatalf("invalid or sensitive report %s", name)
		}
		if strings.HasSuffix(name, ".xml") && !bytes.Contains(data, []byte("<failure")) {
			t.Fatal("invalid experiment presented as success")
		}
		if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			t.Fatalf("report permissions: %v %v", info, err)
		}
	}
}

func TestWorkerProcess(t *testing.T) {
	stage := os.Getenv("INFERNOSIM_TEST_CHECKPOINT")
	if stage == "" {
		return
	}
	var cfg workerConfig
	if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
		os.Exit(2)
	}
	if stage == "timeout" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	if stage == "exit" {
		os.Exit(0)
	}
	if err := json.NewEncoder(os.Stdout).Encode(Attempt{Boundary: stage}); err != nil {
		os.Exit(2)
	}
	if stage != "acknowledged" {
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
		os.Exit(2)
	}
	os.Exit(0)
}

func TestSupervisorKillAndTimeout(t *testing.T) {
	for _, stage := range []string{AfterCommit, "acknowledged", BeforeCommit, "exit", "timeout"} {
		t.Run(stage, func(t *testing.T) {
			timeout := 10 * time.Second
			if stage == "timeout" {
				timeout = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerProcess$")
			cmd.Env = append(os.Environ(), "INFERNOSIM_TEST_CHECKPOINT="+stage)
			cfg := workerConfig{Crash: AfterCommit}
			if stage == "acknowledged" {
				cfg.Crash = NoCrash
			}
			got, err := supervise(cmd, cfg)
			if (stage == AfterCommit || stage == "acknowledged") != (err == nil) || got.Killed != (stage == AfterCommit) || cmd.ProcessState == nil {
				t.Fatalf("bad process outcome: %+v %v %v", got, err, cmd.ProcessState)
			}
		})
	}
}

func TestLostReceiptPreflightAndVerification(t *testing.T) {
	r := Run(t.Context(), Options{DSN: "postgres://user:pw@127.0.0.1:1/db?sslmode=require", BrokerAddress: "127.0.0.1:9092", Mode: "safe", Crash: LostDBResponse, Timeout: time.Second})
	if r.ExitCode() != 2 || !strings.Contains(r.Reason, "sslmode=disable") {
		t.Fatalf("failed preflight: %+v", r)
	}
	r = Report{Mode: "unsafe", Crash: LostDBResponse, Attempts: []Attempt{
		{Number: 1, Boundary: LostDBResponse, Killed: true, Effects: 1, Committed: -1},
		{Number: 2, Boundary: "acknowledged", Effects: 2, Committed: 1},
	}}
	r.evaluate()
	if !r.Verified() || r.Failure != "duplicate_refund" {
		t.Fatalf("expected verified duplicate: %+v", r)
	}
	r.Attempts[0].Killed = false
	if r.Verified() {
		t.Fatal("accepted unexercised historical crash")
	}
}

func TestWorkerMissingReceiptEndpoint(t *testing.T) {
	cfg := workerConfig{Broker: Broker{Group: "infra_case", Topic: "infra_case"}, Refund: Refund{ID: "infra_case", Cents: 2500}, Crash: LostResponse}
	data, _ := json.Marshal(cfg)
	if err := WorkerMain(bytes.NewReader(data), &bytes.Buffer{}, ""); err == nil || !strings.Contains(err.Error(), "missing local refund API") {
		t.Fatalf("unexpected worker preflight: %v", err)
	}
}
