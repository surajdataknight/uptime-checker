package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr)
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uptime-checker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("file", "", "path to a text file with one URL per line (required)")
	workers := flags.Int("workers", 5, "maximum concurrent requests")
	timeout := flags.Duration("timeout", 5*time.Second, "timeout per started request")
	dashboard := flags.Bool("dashboard", false, "monitor continuously and serve the dashboard on http://127.0.0.1:9090")
	interval := flags.Duration("interval", time.Minute, "time between dashboard batches")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *file == "" || *workers < 1 || *timeout <= 0 || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "expected -file PATH, positive -workers and -timeout, and no positional arguments")
		return 2
	}
	if *interval <= 0 {
		fmt.Fprintln(stderr, "-interval must be positive")
		return 2
	}
	targets, err := readTargets(*file)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	client := newClient(*timeout)
	defer client.CloseIdleConnections()
	if *dashboard {
		return runDashboard(ctx, client, targets, *workers, *interval, *file, dashboardAddr, stdout, stderr)
	}
	start := time.Now()
	results := checkBatch(ctx, client, targets, *workers)
	elapsed := time.Since(start)
	counts := make(map[outcome]int)
	for _, r := range results {
		counts[r.outcome]++
		if r.outcome == "" {
			continue
		}
		status := "-"
		if r.status != 0 {
			status = fmt.Sprint(r.status)
		}
		fmt.Fprintf(stdout, "%-8s %3s %9s  %s", r.outcome, status, r.elapsed.Round(time.Microsecond), r.target)
		if r.reason != "" {
			fmt.Fprintf(stdout, "  %s", r.reason)
		}
		fmt.Fprintln(stdout)
	}
	fmt.Fprintf(stdout, "\nTotal: %d | Up: %d | Down: %d | Timeout: %d | Error: %d | Canceled: %d | Skipped: %d | Elapsed: %s\n",
		len(targets), counts[up], counts[down], counts[timedOut], counts[failed], counts[canceled], counts[""], elapsed.Round(time.Microsecond))
	if ctx.Err() != nil {
		return 130
	}
	if counts[up] != len(targets) {
		return 1
	}
	return 0
}
