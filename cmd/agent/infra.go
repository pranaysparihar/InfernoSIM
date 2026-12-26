package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"infernosim/pkg/crashrecovery"
	"infernosim/pkg/infralab"
)

func runInfra(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(os.Stderr, `Usage: infernosim infra <command> [flags]

  doctor    Check local prerequisites without starting services
  reproduce Replay one named refund case with disposable services
  explore   Run paired recovery, network, Redis and Kubernetes controls
  verify    Check a saved exploration against its underlying JSON evidence
  recovery  Kill and restart a Kafka worker against disposable local PostgreSQL
  network   Run isolated HTTP network controls without Docker

Examples:
  infernosim infra doctor
  infernosim infra reproduce --case unsafe-after-offset-commit --lab-root . --report-dir ./loss
  infernosim infra explore --labs network --repeat 3 --report-dir ./stress
  infernosim infra explore --plan
  infernosim infra explore --lab-root . --report-dir ./infra-results
  infernosim infra network --report-dir ./network-results

Use --repeat 1..100 with explore, network, recovery or reproduce.
Single recovery runs require INFERNOSIM_POSTGRES_DSN and a loopback --broker.`)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	switch args[0] {
	case "_worker":
		if err := crashrecovery.WorkerMain(os.Stdin, os.Stdout, os.Getenv("INFERNOSIM_POSTGRES_DSN")); err != nil {
			return 2
		}
		return 0
	case "doctor":
		return runInfraDoctor(args[1:])
	case "reproduce":
		return runInfraRepeated(args[1:], runInfraReproduce)
	case "verify":
		return runInfraVerify(args[1:])
	case "explore":
		return runInfraRepeated(args[1:], runInfraExplore)
	case "network":
		return runInfraRepeated(args[1:], runNetworkLab)
	case "recovery":
		return runInfraRepeated(args[1:], runInfraRecovery)
	default:
		fmt.Fprintln(os.Stderr, "unknown infra command, see infernosim infra --help")
		return 2
	}
}

func runInfraRecovery(args []string) int {
	fs := flag.NewFlagSet("infra recovery", flag.ContinueOnError)
	var opts crashrecovery.Options
	fs.StringVar(&opts.BrokerAddress, "broker", "", "disposable loopback Kafka-compatible broker (host:port)")
	fs.StringVar(&opts.Mode, "mode", "safe", "reference worker (safe or unsafe)")
	fs.StringVar(&opts.Crash, "crash", crashrecovery.AfterCommit, "none, before-db-commit, after-db-commit, after-offset-commit, lost-db-response or lost-http-response")
	fs.DurationVar(&opts.Timeout, "timeout", 90*time.Second, "overall deadline (maximum 5m)")
	out := fs.String("report-dir", "", "new report directory (required)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || crashrecovery.ReserveReportDir(*out) != nil {
		fmt.Fprintln(os.Stderr, "infra recovery requires flags only and a new writable --report-dir")
		return 2
	}
	opts.DSN = os.Getenv("INFERNOSIM_POSTGRES_DSN")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report := crashrecovery.Run(ctx, opts)
	if err := report.Write(*out); err != nil {
		fmt.Fprintf(os.Stderr, "cannot write recovery results: %v\n", err)
		return 2
	}
	fmt.Println(report.Summary())
	return report.ExitCode()
}

func runInfraExplore(args []string) int {
	fs := flag.NewFlagSet("infra explore", flag.ContinueOnError)
	root := fs.String("lab-root", "", "trusted InfernoSIM source checkout whose lab scripts will run (required for Docker)")
	planOnly := fs.Bool("plan", false, "print the selected labs and case IDs without running them")
	out := fs.String("report-dir", "", "new report directory")
	seed := fs.Int64("seed", 43, "stable lab ordering seed")
	budget := fs.Int("budget", 4, "maximum number of whole labs, including paired controls (1..4)")
	labs := fs.String("labs", "recovery,redis,network,kubernetes", "comma-separated labs to include")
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
	plan, err := infralab.NewPlan(*labs, *seed, *budget)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *planOnly {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if enc.Encode(infralab.Report{Plan: plan, Status: "planned", Cases: plan.Cases()}) != nil {
			return 2
		}
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, err := infralab.Run(ctx, plan, *root, *out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	for _, c := range report.Cases {
		fmt.Println(c.ID, c.Status, c.Reason)
	}
	fmt.Printf("Exploration %s (%d scenario groups, %d deferred labs)\n", report.Status, len(report.Cases), len(report.Plan.Deferred))
	switch report.Status {
	case "passed":
		return 0
	case "failed":
		return 1
	default:
		return 2
	}
}

func runInfraVerify(args []string) int {
	fs := flag.NewFlagSet("infra verify", flag.ContinueOnError)
	dir := fs.String("report-dir", "", "existing directory containing a completed passing exploration")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if *dir == "" || fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	r, err := infralab.Verify(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Printf("Verified %d scenario groups across %d labs (%d deferred)\n", len(r.Cases), len(r.Plan.Selected), len(r.Plan.Deferred))
	return 0
}
