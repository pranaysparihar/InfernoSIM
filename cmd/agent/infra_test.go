package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"infernosim/pkg/infralab"
)

// Exercise main as a subprocess so an empty dispatch arm or a zero exit
// with no artifact cannot satisfy the release check.
func TestInfraDispatch(t *testing.T) {
	if os.Getenv("INFERNOSIM_TEST_INFRA_DISPATCH") == "yes" {
		os.Args = append([]string{"infernosim", "infra"}, os.Args[3:]...)
		main()
		os.Exit(77)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestInfraDispatch$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "INFERNOSIM_TEST_INFRA_DISPATCH=yes", "INFERNOSIM_POSTGRES_DSN=postgres://foo:must-not-leak@remote.invalid/db")
		out, err := cmd.CombinedOutput()
		if err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	out, exit := run("explore", "--plan")
	var r infralab.Report
	if exit != 0 || json.Unmarshal([]byte(out), &r) != nil || r.Status != "planned" || len(r.Cases) != 18 {
		t.Fatalf("invalid infra dispatch: exit=%d output=%s", exit, out)
	}
	dir := filepath.Join(t.TempDir(), "proof")
	out, exit = run("recovery", "--report-dir", dir, "--broker", "127.0.0.1:9092")
	data, err := os.ReadFile(filepath.Join(dir, "recovery.json"))
	if err != nil || exit != 2 || !strings.Contains(out, "invalid") || strings.Contains(out+string(data), "must-not-leak") {
		t.Fatalf("invalid experiment: %v %d %q", err, exit, out)
	}
	if _, exit := run("recovery", "--report-dir", dir); exit != 2 {
		t.Fatal("reused report path")
	}
}
