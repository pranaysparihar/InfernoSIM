package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	goversion "go/version"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"infernosim/pkg/infralab"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Fix    string `json:"fix,omitempty"`
}

type doctorReport struct {
	Status string        `json:"status"`
	Labs   []string      `json:"labs"`
	Checks []doctorCheck `json:"checks"`
}

// Probe only local tools and the configured Docker daemon. Never forward
// subprocess output, which can contain host paths and connection details.
func doctorProbe(tool string, args ...string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.WaitDelay = time.Second
	switch tool {
	case "go":
		// A version check must not trigger an automatic toolchain download.
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	case "kubectl":
		cmd.Env = append(os.Environ(), "KUBECONFIG="+os.DevNull)
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	switch tool {
	case "go":
		return goversion.Compare(strings.TrimSpace(string(out)), "go1.26.12") >= 0
	case "docker":
		return strings.TrimSpace(string(out)) == "linux"
	}
	return true
}

func runInfraDoctor(args []string) int {
	return infraDoctor(args, os.Stdout, os.Stderr, doctorProbe)
}

func infraDoctor(args []string, out, stderr io.Writer, probe func(string, ...string) bool) int {
	fs := flag.NewFlagSet("infra doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	labs := fs.String("labs", "recovery,redis,network,kubernetes", "comma-separated labs to check")
	asJSON := fs.Bool("json", false, "print a machine-readable prerequisite report")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	plan, err := infralab.NewPlan(*labs, 43, 4)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	report := doctorReport{Status: "passed", Labs: plan.Selected, Checks: []doctorCheck{}}
	check := func(name, fix string, args ...string) {
		c := doctorCheck{Name: name, Status: "passed"}
		if !probe(name, args...) {
			c.Status, c.Fix, report.Status = "failed", fix, "failed"
		}
		report.Checks = append(report.Checks, c)
	}
	has := func(lab string) bool { return slices.Contains(plan.Selected, lab) }
	if has("recovery") {
		check("go", "Install Go 1.26.12 or newer on PATH.", "env", "GOVERSION")
	}
	if has("recovery") || has("redis") || has("kubernetes") {
		check("bash", "Install Bash on PATH.", "--version")
		if has("redis") {
			check("python3", "Install Python 3 with SQLite support.", "-I", "-B", "-c", "import sqlite3")
		} else {
			check("python3", "Install Python 3 on PATH.", "--version")
		}
		check("docker", "Install Docker and check access to a running Linux container daemon.", "info", "--format", "{{.OSType}}")
	}
	if has("kubernetes") {
		check("kubectl", "Install the kubectl client on PATH.", "version", "--client")
		check("kind", "Install kind on PATH.", "version")
	}
	if *asJSON {
		if err := json.NewEncoder(out).Encode(report); err != nil {
			return 2
		}
	} else {
		if len(report.Checks) == 0 {
			fmt.Fprintln(out, "The network lab needs no external tools.")
		}
		for _, c := range report.Checks {
			fmt.Fprintln(out, strings.TrimSpace(c.Name+" "+c.Status+" "+c.Fix))
		}
		fmt.Fprintln(out, "Prerequisite checks", report.Status)
	}
	if report.Status != "passed" {
		return 1
	}
	return 0
}
