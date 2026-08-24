package config

import (
	"fmt"
	"strings"
	"testing"
)

const validYAML = `
source:
  provider: github
  owner: hamakyo
  token_env: REPOLICA_GITHUB_TOKEN
targets:
  - name: home-gitlab
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: REPOLICA_GITLAB_TOKEN
repositories:
  visibility: [public, private]
  include: []
  exclude: []
sync:
  interval: 10m
  concurrency: 2
  prune: true
  verify: true
backup:
  enabled: false
`

func TestParseValidConfiguration(t *testing.T) {
	cfg, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.Source.Provider != ProviderGitHub || cfg.Source.Owner != "hamakyo" {
		t.Fatalf("unexpected source: %#v", cfg.Source)
	}
	if len(cfg.Targets) != 1 || cfg.Targets[0].Provider != ProviderGitLab {
		t.Fatalf("unexpected targets: %#v", cfg.Targets)
	}
	if cfg.Interval().String() != "10m0s" {
		t.Fatalf("Interval() = %s, want 10m0s", cfg.Interval())
	}
}

func TestParseAppliesSafeDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
source:
  provider: GitHub
  owner: hamakyo
  token_env: GITHUB_TOKEN
targets:
  - name: standby
    provider: GitLab
    url: https://gitlab.example.com/
    namespace: hamakyo
    token_env: GITLAB_TOKEN
`))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.Sync.Interval != "10m0s" {
		t.Fatalf("default interval = %q, want 10m0s", cfg.Sync.Interval)
	}
	if cfg.Sync.Concurrency != 1 {
		t.Fatalf("default concurrency = %d, want 1", cfg.Sync.Concurrency)
	}
	if cfg.Sync.CacheDir != "data/mirrors" {
		t.Fatalf("default cache directory = %q, want data/mirrors", cfg.Sync.CacheDir)
	}
}

func TestParsePreservesConfiguredCacheDirectory(t *testing.T) {
	cfg, err := Parse([]byte(strings.Replace(validYAML, "  verify: true\n", "  verify: true\n  cache_dir: /var/lib/repolica/data/mirrors\n", 1)))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.Sync.CacheDir != "/var/lib/repolica/data/mirrors" {
		t.Fatalf("cache directory = %q, want configured path", cfg.Sync.CacheDir)
	}
}

func TestParseSupportsOrganizationSource(t *testing.T) {
	organizationYAML := strings.Replace(validYAML, "  owner: hamakyo\n", "  organization: repolica\n", 1)
	cfg, err := Parse([]byte(organizationYAML))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.Source.Owner != "" || cfg.Source.Organization != "repolica" {
		t.Fatalf("source = %#v, want organization source", cfg.Source)
	}
}

func TestParseRejectsOwnerAndOrganizationTogether(t *testing.T) {
	bothScopes := strings.Replace(validYAML, "  token_env: REPOLICA_GITHUB_TOKEN\n", "  organization: repolica\n  token_env: REPOLICA_GITHUB_TOKEN\n", 1)
	_, err := Parse([]byte(bothScopes))
	if err == nil || !strings.Contains(err.Error(), "cannot both be configured") {
		t.Fatalf("Parse() error = %v, want mutually-exclusive source scope error", err)
	}
}

func TestParseReportsActionableValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "invalid provider",
			yaml: `
source:
  provider: bitbucket
  owner: hamakyo
  token_env: TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: TARGET_TOKEN
`,
			want: `source.provider must be "github"`,
		},
		{
			name: "missing owner and namespace",
			yaml: `
source:
  provider: github
  token_env: TOKEN
targets:
  - name: standby
    provider: gitlab
    url: https://gitlab.example.com
    token_env: TARGET_TOKEN
`,
			want: "source.owner is required",
		},
		{
			name: "invalid interval",
			yaml: validYAML + "\n",
			want: "unused",
		},
	}

	// Keep the interval case separate so the fixture remains readable.
	cases[2].yaml = strings.Replace(validYAML, "interval: 10m", "interval: sometime", 1)
	cases[2].want = "sync.interval must be a valid positive duration"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatal("Parse() error = nil, want validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse() error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestParseRejectsUnsafeTargetURL(t *testing.T) {
	unsafe := strings.Replace(validYAML, "https://gitlab.example.com", "https://user:password@gitlab.example.com", 1)
	_, err := Parse([]byte(unsafe))
	if err == nil || !strings.Contains(err.Error(), "must not contain username or password") {
		t.Fatalf("Parse() error = %v, want credential URL error", err)
	}
}

func TestTokenResolutionDoesNotStoreOrPrintTokenValue(t *testing.T) {
	t.Setenv("REPOLICA_TEST_TOKEN", "super-secret-token")
	cfg, err := Parse([]byte(strings.Replace(validYAML, "REPOLICA_GITHUB_TOKEN", "REPOLICA_TEST_TOKEN", 1)))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	token, err := cfg.SourceToken()
	if err != nil || token != "super-secret-token" {
		t.Fatalf("SourceToken() = %q, %v", token, err)
	}
	if rendered := fmt.Sprintf("%+v", cfg); strings.Contains(rendered, "super-secret-token") {
		t.Fatalf("config rendering leaked token: %q", rendered)
	}
}

func TestTokenResolutionReportsMissingEnvironmentWithoutValue(t *testing.T) {
	const missing = "REPOLICA_MISSING_TOKEN"
	t.Setenv(missing, "")
	cfg, err := Parse([]byte(strings.Replace(validYAML, "REPOLICA_GITHUB_TOKEN", missing, 1)))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	_, err = cfg.SourceToken()
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("SourceToken() error = %v, want missing environment name", err)
	}
}

func TestParseRejectsOverlappingRepositoryFilters(t *testing.T) {
	overlapping := strings.Replace(validYAML, "include: []", "include: [repolica]", 1)
	overlapping = strings.Replace(overlapping, "exclude: []", "exclude: [repolica]", 1)
	_, err := Parse([]byte(overlapping))
	if err == nil || !strings.Contains(err.Error(), "appears in both") {
		t.Fatalf("Parse() error = %v, want overlap error", err)
	}
}
