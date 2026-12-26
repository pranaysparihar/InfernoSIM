package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"infernosim/pkg/crashrecovery"
	"infernosim/pkg/networklab"
)

func runNetworkLab(args []string) int {
	fs := flag.NewFlagSet("infra network", flag.ContinueOnError)
	out := fs.String("report-dir", "", "new directory for paired network control reports (required)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || crashrecovery.ReserveReportDir(*out) != nil {
		fmt.Fprintln(os.Stderr, "infra network requires flags only and a new writable --report-dir")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report := networklab.Run(ctx)
	if err := report.Write(*out); err != nil {
		fmt.Fprintf(os.Stderr, "cannot write network results: %v\n", err)
		return 2
	}
	for _, c := range report.Cases {
		fmt.Println(c.Summary())
	}
	switch report.Status {
	case "passed":
		return 0
	case "failed":
		return 1
	default:
		return 2
	}
}
