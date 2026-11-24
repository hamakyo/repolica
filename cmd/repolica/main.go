// Command repolica is the pre-alpha CLI for Repolica.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/daemon"
	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/provider/github"
	"github.com/hamakyo/repolica/internal/provider/gitlab"
	"github.com/hamakyo/repolica/internal/replication"
	"github.com/hamakyo/repolica/internal/status"
	"github.com/hamakyo/repolica/internal/verify"
)

const version = "0.1.0-pre-alpha"

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	if mirror.MaybeRunAskPass(os.Args[1:], os.Stdout) {
		return
	}
	if err := mirror.EnableSelfAskPass(); err != nil {
		fmt.Fprintf(os.Stderr, "repolica: %v\n", err)
		os.Exit(exitFailure)
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelp(args[0]) {
		printUsage(stdout)
		return exitOK
	}
	if args[0] == "--version" || args[0] == "-v" {
		fmt.Fprintf(stdout, "repolica %s\n", version)
		return exitOK
	}
	if args[0] == "help" {
		if len(args) == 1 {
			printUsage(stdout)
			return exitOK
		}
		if len(args) == 2 && knownCommand(args[1]) {
			printCommandUsage(args[1], stdout)
			return exitOK
		}
		fmt.Fprintf(stderr, "unknown help topic %q\n", strings.Join(args[1:], " "))
		return exitUsage
	}

	switch args[0] {
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "sync":
		return runSync(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		printUsage(stderr)
		return exitUsage
	}
}

type syncOptions struct {
	configPath string
	once       bool
}

func runSync(args []string, stdout, stderr io.Writer) int {
	options, result := parseSyncFlags(args, stderr)
	if result == flagHelp {
		return exitOK
	}
	if result != flagOK {
		return exitUsage
	}

	cfg, err := config.Load(options.configPath)
	if err != nil {
		fmt.Fprintf(stderr, "sync: %v\n", err)
		return exitFailure
	}
	service, err := newReplicationService(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "sync: %v\n", err)
		return exitFailure
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runOnce := func(runContext context.Context) error {
		report, runErr := service.RunOnce(runContext)
		if err := replication.WriteHuman(stdout, report); err != nil {
			return fmt.Errorf("write sync report: %w", err)
		}
		return runErr
	}

	if options.once {
		if err := runOnce(ctx); err != nil {
			if !errors.Is(err, context.Canceled) {
				fmt.Fprintf(stderr, "sync: %v\n", err)
			}
			return exitFailure
		}
		return exitOK
	}

	fmt.Fprintf(stdout, "sync: running every %s\n", cfg.Interval())
	scheduler := &daemon.Scheduler{
		Interval: cfg.Interval(),
		Job:      runOnce,
		OnError: func(runErr error) {
			fmt.Fprintf(stderr, "sync: %v\n", runErr)
		},
	}
	if err := scheduler.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "sync: %v\n", err)
		return exitFailure
	}
	return exitOK
}

func newReplicationService(cfg config.Config) (*replication.Service, error) {
	sourceToken, err := cfg.SourceToken()
	if err != nil {
		return nil, fmt.Errorf("source credentials: %w", err)
	}
	sourceClient, err := github.NewClient(sourceToken, nil)
	if err != nil {
		return nil, err
	}
	source, err := github.NewSourceWithClient(cfg.Source, cfg.Repositories, sourceClient)
	if err != nil {
		return nil, err
	}

	targets := make([]replication.Target, 0, len(cfg.Targets))
	for _, targetConfig := range cfg.Targets {
		targetToken, err := targetConfig.Token()
		if err != nil {
			return nil, fmt.Errorf("target %q credentials: %w", targetConfig.Name, err)
		}
		targetClient, err := gitlab.NewClientWithBaseURL(targetConfig.URL, targetToken, nil)
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", targetConfig.Name, err)
		}
		target, err := gitlab.NewTargetWithClient(targetConfig, targetClient)
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", targetConfig.Name, err)
		}
		targets = append(targets, replication.Target{
			Name:    targetConfig.Name,
			Adapter: target,
			Credentials: mirror.Credentials{
				Username: "oauth2",
				Password: targetToken,
			},
		})
	}

	engine, err := mirror.NewEngine(mirror.EngineConfig{
		CacheDir:    cfg.Sync.CacheDir,
		Concurrency: cfg.Sync.Concurrency,
		Prune:       cfg.Sync.Prune,
	})
	if err != nil {
		return nil, err
	}
	var verifier replication.Verifier
	if cfg.Sync.Verify {
		configuredVerifier, err := verify.NewVerifier(verify.VerifierConfig{Concurrency: cfg.Sync.Concurrency})
		if err != nil {
			return nil, err
		}
		verifier = configuredVerifier
	}
	return replication.NewService(replication.ServiceConfig{
		Source: source,
		SourceCredentials: mirror.Credentials{
			Username: "x-access-token",
			Password: sourceToken,
		},
		Targets:  targets,
		Syncer:   engine,
		Verify:   cfg.Sync.Verify,
		Verifier: verifier,
	})
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	configPath, jsonOutput, result := parseStatusFlags(args, stderr)
	if result == flagHelp {
		return exitOK
	}
	if result != flagOK {
		return exitUsage
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return exitFailure
	}

	ctx := context.Background()
	sourceToken, err := cfg.SourceToken()
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return exitFailure
	}
	source, err := github.NewSource(cfg.Source, cfg.Repositories, nil)
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return exitFailure
	}
	repositories, err := source.Discover(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "status: discover source repositories: %v\n", err)
		return exitFailure
	}

	requests := make([]verify.Request, 0, len(repositories)*len(cfg.Targets))
	for _, targetConfig := range cfg.Targets {
		targetToken, err := targetConfig.Token()
		if err != nil {
			fmt.Fprintf(stderr, "status: target %q: %v\n", targetConfig.Name, err)
			return exitFailure
		}
		target, err := gitlab.NewTarget(targetConfig, nil)
		if err != nil {
			fmt.Fprintf(stderr, "status: target %q: %v\n", targetConfig.Name, err)
			return exitFailure
		}
		lookup, ok := any(target).(provider.RepositoryLookup)
		if !ok {
			fmt.Fprintf(stderr, "status: target %q does not support repository lookup\n", targetConfig.Name)
			return exitFailure
		}

		for _, repository := range repositories {
			request := verify.Request{
				Repository: repository,
				TargetName: targetConfig.Name,
				SourceCredentials: mirror.Credentials{
					Username: "x-access-token",
					Password: sourceToken,
				},
				TargetCredentials: mirror.Credentials{
					Username: "oauth2",
					Password: targetToken,
				},
			}
			targetRepository, err := lookup.LookupRepository(ctx, repository)
			if err != nil {
				var missing *gitlab.ProjectNotFoundError
				if errors.As(err, &missing) {
					request.TargetMissing = true
				} else {
					request.TargetError = err
				}
			} else {
				request.Target = targetRepository
			}
			requests = append(requests, request)
		}
	}

	verifier, err := verify.NewVerifier(verify.VerifierConfig{Concurrency: cfg.Sync.Concurrency})
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return exitFailure
	}
	report := verifier.VerifyAll(ctx, requests)
	if jsonOutput {
		err = status.WriteJSON(stdout, report)
	} else {
		err = status.WriteHuman(stdout, report)
	}
	if err != nil {
		fmt.Fprintf(stderr, "status: write report: %v\n", err)
		return exitFailure
	}
	if report.HasProblems() {
		return exitFailure
	}
	return exitOK
}

func runCheck(args []string, stdout, stderr io.Writer) int {
	configPath, result := parseConfigFlag("check", args, stderr)
	if result == flagHelp {
		return exitOK
	}
	if result != flagOK {
		return exitUsage
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "check: %v\n", err)
		return exitFailure
	}

	fmt.Fprintf(stdout, "configuration OK\n")
	scope := cfg.Source.Owner
	if cfg.Source.Organization != "" {
		scope = "organization:" + cfg.Source.Organization
	}
	fmt.Fprintf(stdout, "source: %s/%s\n", cfg.Source.Provider, scope)
	fmt.Fprintf(stdout, "targets: %d\n", len(cfg.Targets))
	fmt.Fprintf(stdout, "sync interval: %s\n", cfg.Sync.Interval)
	return exitOK
}

type flagResult uint8

const (
	flagOK flagResult = iota
	flagError
	flagHelp
)

func parseConfigFlag(command string, args []string, stderr io.Writer) (string, flagResult) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "repolica.yaml", "path to the YAML configuration file")
	flags.Usage = func() { printCommandUsage(command, stderr) }
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return "", flagHelp
		}
		return "", flagError
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", command, flags.Arg(0))
		return "", flagError
	}
	return *configPath, flagOK
}

func parseSyncFlags(args []string, stderr io.Writer) (syncOptions, flagResult) {
	flags := flag.NewFlagSet("sync", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "repolica.yaml", "path to the YAML configuration file")
	once := flags.Bool("once", false, "run one synchronization and exit")
	flags.Usage = func() { printCommandUsage("sync", stderr) }
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return syncOptions{}, flagHelp
		}
		return syncOptions{}, flagError
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "sync: unexpected argument %q\n", flags.Arg(0))
		return syncOptions{}, flagError
	}
	return syncOptions{configPath: *configPath, once: *once}, flagOK
}

func parseStatusFlags(args []string, stderr io.Writer) (string, bool, flagResult) {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "repolica.yaml", "path to the YAML configuration file")
	jsonOutput := flags.Bool("json", false, "write machine-readable JSON output")
	flags.Usage = func() { printCommandUsage("status", stderr) }
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return "", false, flagHelp
		}
		return "", false, flagError
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "status: unexpected argument %q\n", flags.Arg(0))
		return "", false, flagError
	}
	return *configPath, *jsonOutput, flagOK
}

func knownCommand(command string) bool {
	switch command {
	case "check", "sync", "status":
		return true
	default:
		return false
	}
}

func isHelp(value string) bool {
	return value == "--help" || value == "-h"
}

func printUsage(writer io.Writer) {
	fmt.Fprintln(writer, "Repolica — self-hosted Git repository replication (pre-alpha)")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Usage:")
	fmt.Fprintln(writer, "  repolica <command> [options]")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Commands:")
	fmt.Fprintln(writer, "  check   validate a configuration file")
	fmt.Fprintln(writer, "  sync    synchronize configured repositories")
	fmt.Fprintln(writer, "  status  show replication health")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Use 'repolica <command> --help' for command options.")
}

func printCommandUsage(command string, writer io.Writer) {
	fmt.Fprintf(writer, "Usage: repolica %s [options]\n\n", command)
	switch command {
	case "check":
		fmt.Fprintln(writer, "Validate and summarize a Repolica YAML configuration without resolving token values.")
	case "sync":
		fmt.Fprintln(writer, "Synchronize configured repositories once or continuously at sync.interval.")
	case "status":
		fmt.Fprintln(writer, "Compare source and target Git refs and report replication health.")
	}
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Options:")
	fmt.Fprintln(writer, "  --config string")
	fmt.Fprintln(writer, "        path to the YAML configuration file (default \"repolica.yaml\")")
	if command == "sync" {
		fmt.Fprintln(writer, "  --once")
		fmt.Fprintln(writer, "        run one synchronization and exit")
	}
	if command == "status" {
		fmt.Fprintln(writer, "  --json")
		fmt.Fprintln(writer, "        write machine-readable JSON output")
	}
}
