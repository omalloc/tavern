package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/runner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ok, err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tbench:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (bool, error) {
	flags := flag.NewFlagSet("tbench run", flag.ContinueOnError)
	file := flags.String("f", "", "scenario YAML")
	dir := flags.String("out", "tbench-"+time.Now().Format("20060102-150405.000"), "new directory for summary.json and intervals.jsonl")
	if len(args) == 0 || args[0] != "run" {
		return false, fmt.Errorf("usage: tbench run -f scenario.yaml [-out directory]")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return true, nil
		}
		return false, err
	}
	if *file == "" || flags.NArg() != 0 {
		return false, fmt.Errorf("expected -f scenario.yaml [-out directory]")
	}
	cfg, err := bench.LoadFile(*file)
	if err != nil {
		return false, err
	}
	if err := os.Mkdir(*dir, 0755); err != nil {
		return false, err
	}
	series, err := os.Create(filepath.Join(*dir, "intervals.jsonl"))
	if err != nil {
		return false, err
	}
	result, err := runner.Run(ctx, cfg, os.Stdout, series)
	closeErr := series.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(*dir, "summary.json"), append(data, '\n'), 0644); err != nil {
		return false, err
	}
	if result.Eviction != nil {
		if err := result.Eviction.WriteFiles(*dir, result.Passed); err != nil {
			return false, err
		}
	}
	if b := result.Best; b != nil {
		fmt.Printf("highest passing target=%d median_success_qps=%.2f range=[%.2f,%.2f] lower_bound=%t\n", b.Target, b.Median, b.Min, b.Max, b.LowerBound)
	}
	fmt.Printf("passed=%t reports=%s\n", result.Passed, *dir)
	return result.Passed, nil
}
