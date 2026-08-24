// Command repolica is the pre-alpha CLI for Repolica.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/provider/github"
	"github.com/hamakyo/repolica/internal/provider/gitlab"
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
		return runPlaceholder(args[0], args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		printUsage(stderr)
		return exitUsage
	}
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

func runPlaceholder(command string, args []string, stdout, stderr io.Writer) int {
	configPath, result := parseConfigFlag(command, args, stderr)
	if result == flagHelp {
		return exitOK
	}
	if result != flagOK {
		return exitUsage
	}
	if _, err := config.Load(configPath); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return exitFailure
	}
	fmt.Fprintf(stderr, "%s: command is not implemented yet in %s\n", command, version)
	return exitFailure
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
		fmt.Fprintln(writer, "Synchronize configured repositories (pre-alpha command skeleton).")
	case "status":
		fmt.Fprintln(writer, "Compare source and target Git refs and report replication health.")
	}
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Options:")
	fmt.Fprintln(writer, "  --config string")
	fmt.Fprintln(writer, "        path to the YAML configuration file (default \"repolica.yaml\")")
	if command == "status" {
		fmt.Fprintln(writer, "  --json")
		fmt.Fprintln(writer, "        write machine-readable JSON output")
	}
}
