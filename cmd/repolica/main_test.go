package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunHelpIdentifiesPreAlphaCLI(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"--help"}, &stdout, &stderr); got != exitOK {
		t.Fatalf("run() exit code = %d, want %d", got, exitOK)
	}
	for _, want := range []string{"pre-alpha", "check", "sync", "status"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("help output does not contain %q: %s", want, stdout.String())
		}
	}
}

func TestRunCheckValidatesConfiguration(t *testing.T) {
	path := writeConfig(t, `
source:
  provider: github
  owner: hamakyo
  token_env: GITHUB_TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: GITLAB_TOKEN
sync:
  interval: 15m
`)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"check", "--config", path}, &stdout, &stderr); got != exitOK {
		t.Fatalf("run() exit code = %d, stderr = %s", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "configuration OK") {
		t.Fatalf("stdout = %q, want successful check", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "GITHUB_TOKEN") {
		t.Fatalf("check output exposed token environment configuration: %q", stdout.String()+stderr.String())
	}
}

func TestRunCheckReturnsFailureForInvalidConfiguration(t *testing.T) {
	path := writeConfig(t, `
source:
  provider: github
  owner: hamakyo
  token_env: GITHUB_TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: GITLAB_TOKEN
sync:
  interval: not-a-duration
`)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"check", "--config", path}, &stdout, &stderr); got != exitFailure {
		t.Fatalf("run() exit code = %d, want %d", got, exitFailure)
	}
	if !strings.Contains(stderr.String(), "sync.interval") {
		t.Fatalf("stderr = %q, want interval error", stderr.String())
	}
}

func TestRunCommandHelp(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"check", "--help"}, &stdout, &stderr); got != exitOK {
		t.Fatalf("run() exit code = %d, want %d", got, exitOK)
	}
	if !strings.Contains(stderr.String(), "Usage: repolica check") {
		t.Fatalf("stderr = %q, want command usage", stderr.String())
	}
}

func TestRunStatusHelpIncludesJSONOption(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"status", "--help"}, &stdout, &stderr); got != exitOK {
		t.Fatalf("run() exit code = %d, want %d", got, exitOK)
	}
	if !strings.Contains(stderr.String(), "--json") {
		t.Fatalf("status help = %q, want JSON option", stderr.String())
	}
}

func TestRunSyncHelpIncludesOnceOption(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"sync", "--help"}, &stdout, &stderr); got != exitOK {
		t.Fatalf("run() exit code = %d, want %d", got, exitOK)
	}
	if !strings.Contains(stderr.String(), "--once") {
		t.Fatalf("sync help = %q, want once option", stderr.String())
	}
}

func TestRunSyncOnceFailsBeforeNetworkWhenSourceCredentialIsMissing(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	path := writeConfig(t, `
source:
  provider: github
  owner: hamakyo
  token_env: GITHUB_TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: GITLAB_TOKEN
sync:
  interval: 15m
  cache_dir: data/mirrors
`)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"sync", "--once", "--config", path}, &stdout, &stderr); got != exitFailure {
		t.Fatalf("run() exit code = %d, want %d", got, exitFailure)
	}
	if !strings.Contains(stderr.String(), "GITHUB_TOKEN") {
		t.Fatalf("stderr = %q, want missing source credential", stderr.String())
	}
}

func TestRunStatusFailsBeforeNetworkWhenSourceCredentialIsMissing(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	path := writeConfig(t, `
source:
  provider: github
  owner: hamakyo
  token_env: GITHUB_TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: GITLAB_TOKEN
sync:
  interval: 15m
`)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := run([]string{"status", "--config", path}, &stdout, &stderr); got != exitFailure {
		t.Fatalf("run() exit code = %d, want %d", got, exitFailure)
	}
	if !strings.Contains(stderr.String(), "GITHUB_TOKEN") {
		t.Fatalf("stderr = %q, want missing source credential", stderr.String())
	}
}

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, "repolica.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	return path
}
