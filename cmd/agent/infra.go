package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"infernosim/pkg/crashrecovery"
)

func runInfra(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim infra recovery --broker 127.0.0.1:9092 --mode safe --crash after-db-commit --report-dir NEW_DIR\nRequires INFERNOSIM_POSTGRES_DSN and disposable local services.")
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
	case "recovery":
		return runInfraRecovery(args[1:])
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
	fs.StringVar(&opts.Crash, "crash", crashrecovery.AfterCommit, "none, before-db-commit, after-db-commit or lost-http-response")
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
