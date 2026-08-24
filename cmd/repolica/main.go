// Command repolica is the pre-alpha CLI for Repolica.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hamakyo/repolica/internal/config"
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
	case "sync", "status":
		return runPlaceholder(args[0], args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		printUsage(stderr)
		return exitUsage
	}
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
		fmt.Fprintln(writer, "Show replication health (pre-alpha command skeleton).")
	}
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "Options:")
	fmt.Fprintln(writer, "  --config string")
	fmt.Fprintln(writer, "        path to the YAML configuration file (default \"repolica.yaml\")")
}
