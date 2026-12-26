package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInfraRepeated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "campaign")
	calls := 0
	run := func(args []string) int {
		calls++
		want := "--report-dir=" + filepath.Join(dir, fmt.Sprintf("run-%03d", calls))
		if len(args) != 2 || args[0] != "--labs=redis" || args[1] != want {
			t.Fatalf("unexpected arguments: %q", args)
		}
		if calls == 1 {
			return 1
		}
		return 0
	}
	args := []string{"--report-dir", dir, "--repeat=3", "--labs=redis"}
	if code := runInfraRepeated(args, run); code != 1 || calls != 3 {
		t.Fatalf("got %d, %d runs", code, calls)
	}
	for _, invalid := range [][]string{args, {"--repeat", "2"}, {"--repeat", "0"}, {"--repeat=101"}, {"--repeat=abc"}, {"--repeat=2", "--repeat=3"}, {"--repeat=2", "--plan"}, {"--report-dir"}} {
		if runInfraRepeated(invalid, run) != 2 || calls != 3 {
			t.Fatalf("accepted %q", invalid)
		}
	}
	calls = 0
	if runInfraRepeated([]string{"--report-dir=" + dir + "-invalid", "--repeat", "3"}, func([]string) int { calls++; return 2 }) != 2 || calls != 1 {
		t.Fatal("did not stop on invalid run")
	}
}

func TestInfraReproduceSingle(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil || runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "crash-recovery-smoke.sh")
	const fixture = `set -eu
test "$INFERNOSIM_RECOVERY_CASE" = unsafe-after-offset-commit
mkdir -p "$1/$INFERNOSIM_RECOVERY_CASE"
cat > "$1/$INFERNOSIM_RECOVERY_CASE/recovery.json" <<'JSON'
{"version":1,"run_id":"fixture","mode":"unsafe","crash":"after-offset-commit",
 "status":"failed","failure":"missing_refund","committed_offset":2,"effects":0,
 "seed_offset":0,"redelivered":false,"attempts":[
 {"attempt":1,"delivery_offset":0,"killed":true,"boundary":"after-offset-commit","durable_effects":0,"committed_offset":1},
 {"attempt":2,"delivery_offset":1,"killed":false,"boundary":"sentinel-acknowledged","durable_effects":0,"committed_offset":2}]}
JSON
`
	t.Setenv("INFERNOSIM_RECOVERY_CASE", "safe-none")
	for i, src := range []string{fixture, strings.Replace(fixture, "sentinel-acknowledged", "wrong", 1), fixture + "mkdir \"$1/other\"\n", "exit 1\n"} {
		if err := os.WriteFile(script, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		args := []string{"--case", "unsafe-after-offset-commit", "--lab-root", root, "--report-dir", filepath.Join(root, fmt.Sprint(i))}
		code := runInfraReproduce(args)
		if (i == 0 && code != 1) || (i > 0 && code != 2) {
			t.Fatalf("case %d returned %d", i, code)
		}
	}
}

func TestInfraReproduceRejectsInvalidCase(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "proof")
	for _, id := range []string{"", "safe-../unsafe", "foo-before-db-commit", "safe-none;false"} {
		if runInfraReproduce([]string{"--case", id, "--lab-root", root, "--report-dir", out}) != 2 {
			t.Fatal("accepted invalid case")
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("invalid case created output")
		}
	}
}
