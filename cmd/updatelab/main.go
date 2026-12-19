package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/device"
	"github.com/suhanthiru/linux-ab-update-lab/internal/lab"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

const usage = `Usage: updatelab COMMAND [flags]

  publish-fixture  Generate a signed toy release in a new directory
  serve            Serve fixtures over local HTTP
  init             Create a device with a pinned fixture verifier
  update           Attempt an update and emit phase events
  status           Read the durable checkpoint
  recover          Reconcile a device after interruption
  demo             Run the interruption and canary walkthrough
  benchmark        Compare resumed download with restart from zero
  crash-matrix     Terminate and restart child updaters at durable boundaries
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return nil
	}
	command, args := args[0], args[1:]
	switch command {
	case "publish-fixture":
		return publishFixture(args)
	case "serve":
		return serve(ctx, args)
	case "init":
		return initDevice(args)
	case "status", "recover":
		return showDevice(command, args)
	case "update":
		return update(ctx, args)
	case "demo", "crash-matrix", "benchmark":
		return experiment(ctx, command, args)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}
}

func publishFixture(args []string) error {
	flags := flag.NewFlagSet("publish-fixture", flag.ContinueOnError)
	dir := flags.String("dir", "", "new release directory")
	version := flags.String("version", "v2", "fixture version label")
	sequence := flags.Int("sequence", 2, "monotonic fixture sequence")
	size := flags.Int64("size", 1<<20, "fixture payload bytes")
	seed := flags.Int64("seed", 2027, "synthetic payload seed")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("-dir is required")
	}
	if err := os.MkdirAll(filepath.Dir(*dir), 0o700); err != nil {
		return err
	}
	publisher, err := release.NewPublisher()
	if err != nil {
		return err
	}
	value, err := publisher.Publish(*dir, *version, *sequence, *size, *seed)
	if err != nil {
		return err
	}
	return printJSON(value)
}

func serve(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	dir := flags.String("dir", "", "published release directory")
	address := flags.String("listen", "127.0.0.1:8080", "loopback listen address")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("-dir is required")
	}
	if _, err := os.Stat(filepath.Join(*dir, release.MetadataFilename)); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(*address)
	if err != nil {
		return err
	}
	if err := release.ValidateLoopbackAddr(host); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *address)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           release.Handler(*dir, release.TransferProfile{}),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second,
	}
	if err := printJSON(map[string]string{"origin": "http://" + listener.Addr().String()}); err != nil {
		return err
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		server.Shutdown(grace)
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	return err
}

func initDevice(args []string) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	dir := flags.String("device", "", "new device directory")
	public := flags.String("verifier", "", "path to the fixture verifier to pin")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *public == "" {
		return errors.New("-device and -verifier are required")
	}
	trust, err := os.ReadFile(*public)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*dir), 0o700); err != nil {
		return err
	}
	store := device.Store{Root: *dir}
	if err := store.Init(trust); err != nil {
		return err
	}
	return printState(store.Status())
}

func showDevice(command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	dir := flags.String("device", "", "device directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("-device is required")
	}
	store := device.Store{Root: *dir}
	if command == "recover" {
		return printState(store.Recover())
	}
	return printState(store.Status())
}

func update(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	dir := flags.String("device", "", "device directory")
	origin := flags.String("origin", "", "loopback fixture origin")
	timeout := flags.Duration("timeout", 10*time.Second, "per-request timeout")
	attempts := flags.Int("attempts", 1, "maximum attempts after interrupted transfers")
	restart := flags.Bool("restart", false, "discard partial download on each attempt")
	space := flags.Int64("space-limit", 0, "simulated size limit in bytes, or 0")
	failHealth := flags.Bool("fail-health", false, "make the simulated candidate unhealthy")
	healthDelay := flags.Duration("health-delay", 0, "mock health check delay")
	terminate := flags.String("terminate-at", "", "simulated process termination checkpoint")
	quiet := flags.Bool("quiet", false, "omit structured progress events on stderr")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *origin == "" || *attempts < 1 || *attempts > 5 ||
		*space < 0 || *healthDelay < 0 || *healthDelay > 30*time.Second {
		return errors.New("provide -device, -origin, and valid retry and simulator options")
	}
	if *terminate != "" && !slices.Contains(device.BenchmarkPoints(), *terminate) {
		return errors.New("unknown termination checkpoint")
	}
	client, err := release.NewClient(*origin, *timeout)
	if err != nil {
		return err
	}
	defer client.Close()
	store := device.Store{Root: *dir}
	options := device.Options{
		Restart: *restart, SpaceLimit: *space,
		HealthCheck: mockCheck(*failHealth, *healthDelay),
		Failpoint: func(point string) {
			if point == *terminate {
				os.Exit(lab.CrashExitCode)
			}
		},
	}
	if !*quiet {
		logger := json.NewEncoder(os.Stderr)
		options.OnEvent = func(event device.Event) { _ = logger.Encode(event) }
	}
	outcome, err := updateWithRetry(ctx, store, client, options, *attempts)
	return errors.Join(printJSON(outcome), err)
}

type retryOutcome struct {
	device.Result
	Attempts             int   `json:"attempts"`
	TotalDownloadedBytes int64 `json:"total_downloaded_bytes"`
}

func updateWithRetry(
	ctx context.Context, store device.Store, client *release.Client, options device.Options, attempts int,
) (retryOutcome, error) {
	var outcome retryOutcome
	for attempt := 1; ; attempt++ {
		options.Attempt = fmt.Sprintf("%d-%d", os.Getpid(), attempt)
		result, err := store.Update(ctx, client, options)
		outcome.Result = result
		outcome.Attempts = attempt
		outcome.TotalDownloadedBytes += result.DownloadedBytes
		if attempt == attempts || !errors.Is(err, release.ErrIncompleteTransfer) || ctx.Err() != nil {
			return outcome, err
		}
		timer := time.NewTimer(time.Duration(1<<(attempt-1)) * 75 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return outcome, ctx.Err()
		case <-timer.C:
		}
	}
}

func mockCheck(fail bool, delay time.Duration) func(context.Context, device.Installation) error {
	return func(ctx context.Context, _ device.Installation) error {
		if delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
		if fail {
			return errors.New("fixture unhealthy")
		}
		return nil
	}
}

func experiment(ctx context.Context, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	out := flags.String("out", "results/local", "directory for measured output")
	config := lab.BenchmarkConfig{}
	if command == "benchmark" {
		flags.IntVar(&config.Trials, "trials", 7, "paired trials")
		flags.Int64Var(&config.Size, "size", 8<<20, "payload bytes")
		flags.Int64Var(&config.InterruptAt, "interrupt-after", 3<<20, "bytes received before server disconnects")
		flags.DurationVar(&config.Delay, "read-delay", 200*time.Microsecond, "local per-read pacing")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	var err error
	switch command {
	case "demo":
		err = lab.Demo(ctx, *out)
	case "crash-matrix":
		err = lab.Matrix(ctx, *out)
	case "benchmark":
		err = lab.Benchmark(ctx, *out, config)
	}
	if err != nil {
		return err
	}
	fmt.Printf("%s results written to %s\n", command, *out)
	return nil
}

func printState(value device.State, err error) error {
	if err != nil {
		return err
	}
	return printJSON(value)
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
