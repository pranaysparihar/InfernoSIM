package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"infernosim/pkg/crashrecovery"
)

// Keep each repeat independent, including its report directory. Continue
// after a verified violation but stop if a run could not be verified.
func runInfraRepeated(args []string, run func([]string) int) int {
	var rest []string
	var out string
	count := 1
	seenRepeat, seenDir, plan := false, false, false
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		switch name {
		case "--repeat", "-repeat", "--report-dir", "-report-dir":
			if !inline {
				i++
				if i >= len(args) {
					fmt.Fprintln(os.Stderr, "Missing flag value for", name)
					return 2
				}
				value = args[i]
			}
			if name == "--repeat" || name == "-repeat" {
				n, err := strconv.Atoi(value)
				if err != nil || seenRepeat || n < 1 || n > 100 {
					fmt.Fprintln(os.Stderr, "--repeat requires one integer from 1 to 100")
					return 2
				}
				count, seenRepeat = n, true
			} else {
				if seenDir {
					fmt.Fprintln(os.Stderr, "Supply only one --report-dir")
					return 2
				}
				out, seenDir = value, true
			}
		default:
			if name == "--plan" || name == "-plan" {
				plan = true
			}
			rest = append(rest, args[i])
		}
	}
	if count == 1 {
		if seenDir {
			rest = append(rest, "--report-dir="+out)
		}
		return run(rest)
	}
	if plan || crashrecovery.ReserveReportDir(out) != nil {
		fmt.Fprintln(os.Stderr, "Repeated runs need a new --report-dir and cannot use --plan")
		return 2
	}
	status := 0
	for i := 1; i <= count; i++ {
		dir := filepath.Join(out, fmt.Sprintf("run-%03d", i))
		fmt.Printf("Run %d of %d in %s\n", i, count, dir)
		code := run(append(rest, "--report-dir="+dir))
		if code != 0 && code != 1 {
			return code
		}
		status = max(status, code)
	}
	return status
}

func runInfraReproduce(args []string) int {
	fs := flag.NewFlagSet("infra reproduce", flag.ContinueOnError)
	id := fs.String("case", "", "safe- or unsafe- followed by a recovery boundary")
	root := fs.String("lab-root", "", "trusted InfernoSIM source checkout")
	dir := fs.String("report-dir", "", "new report directory")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	mode, boundary, _ := strings.Cut(*id, "-")
	if fs.NArg() != 0 || *root == "" || *dir == "" || (mode != "safe" && mode != "unsafe") {
		fs.Usage()
		return 2
	}
	switch boundary {
	case crashrecovery.NoCrash, crashrecovery.BeforeCommit, crashrecovery.AfterCommit, crashrecovery.LostResponse, crashrecovery.LostDBResponse, crashrecovery.EarlyAck:
	default:
		fmt.Fprintln(os.Stderr, "Unknown recovery case")
		return 2
	}
	out, err := filepath.Abs(*dir)
	if err != nil || os.MkdirAll(filepath.Dir(out), 0700) != nil {
		fmt.Fprintln(os.Stderr, "Cannot prepare the report directory")
		return 2
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "A new report directory is required")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := exec.CommandContext(ctx, "bash", "scripts/crash-recovery-smoke.sh", out)
	cmd.Dir = *root
	cmd.Env = append(cmd.Environ(), "INFERNOSIM_RECOVERY_CASE="+*id)
	// Print one summary after checking the evidence, keeping script errors visible.
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 2 * time.Minute
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "Recovery reproduction did not complete")
		return 2
	}
	entries, err := os.ReadDir(out)
	if err != nil || len(entries) != 1 || entries[0].Name() != *id || !entries[0].IsDir() {
		fmt.Fprintln(os.Stderr, "Expected exactly one recovery case")
		return 2
	}
	data, err := os.ReadFile(filepath.Join(out, *id, "recovery.json"))
	var report crashrecovery.Report
	wantFailure := ""
	if mode == "unsafe" {
		switch boundary {
		case crashrecovery.EarlyAck:
			wantFailure = "missing_refund"
		case crashrecovery.AfterCommit, crashrecovery.LostResponse, crashrecovery.LostDBResponse:
			wantFailure = "duplicate_refund"
		}
	}
	if err != nil || json.Unmarshal(data, &report) != nil || report.Version != 1 || report.RunID == "" ||
		report.Mode != mode || report.Crash != boundary || report.Failure != wantFailure || !report.Verified() {
		fmt.Fprintln(os.Stderr, "Missing or inconsistent recovery evidence")
		return 2
	}
	fmt.Println(report.Summary())
	return report.ExitCode()
}
