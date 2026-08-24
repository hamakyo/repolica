package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/provider/github"
	"github.com/hamakyo/repolica/internal/provider/gitlab"
	"github.com/hamakyo/repolica/internal/status"
	"github.com/hamakyo/repolica/internal/verify"
	"gopkg.in/yaml.v3"
)

const (
	liveE2EEnabledEnv         = "REPOLICA_E2E"
	liveE2EGitHubTokenEnv     = "REPOLICA_E2E_GITHUB_TOKEN"
	liveE2EGitLabTokenEnv     = "REPOLICA_E2E_GITLAB_TOKEN"
	liveE2EGitHubOwnerEnv     = "REPOLICA_E2E_GITHUB_OWNER"
	liveE2EPublicRepoEnv      = "REPOLICA_E2E_GITHUB_PUBLIC_REPOSITORY"
	liveE2EPrivateRepoEnv     = "REPOLICA_E2E_GITHUB_PRIVATE_REPOSITORY"
	liveE2EGitLabURLEnv       = "REPOLICA_E2E_GITLAB_URL"
	liveE2EGitLabNamespaceEnv = "REPOLICA_E2E_GITLAB_NAMESPACE"
	liveE2EBranchEnv          = "REPOLICA_E2E_EXPECTED_BRANCH"
	liveE2ETagEnv             = "REPOLICA_E2E_EXPECTED_TAG"
	liveE2ERuntimeGitHubEnv   = "REPOLICA_GITHUB_TOKEN"
	liveE2ERuntimeGitLabEnv   = "REPOLICA_GITLAB_TOKEN"
)

type liveE2EEnvironment struct {
	githubToken     string
	gitlabToken     string
	githubOwner     string
	publicRepo      string
	privateRepo     string
	gitlabURL       string
	gitlabNamespace string
	expectedBranch  string
	expectedTag     string
}

// TestLiveReplicationE2E exercises the public CLI path against real GitHub
// and GitLab instances. It is deliberately opt-in because it creates missing
// GitLab projects and requires credentials with write access to GitLab.
func TestLiveReplicationE2E(t *testing.T) {
	environment := loadLiveE2EEnvironment(t)
	t.Setenv(liveE2ERuntimeGitHubEnv, environment.githubToken)
	t.Setenv(liveE2ERuntimeGitLabEnv, environment.gitlabToken)

	ctx := context.Background()
	client, err := github.NewClient(environment.githubToken, nil)
	if err != nil {
		t.Fatalf("create GitHub client: %s", redactLiveE2EError(err, environment))
	}
	source, err := github.NewSourceWithClient(
		config.SourceConfig{
			Provider: config.ProviderGitHub,
			Owner:    environment.githubOwner,
		},
		config.RepositoryFilter{
			Visibility: []config.Visibility{config.VisibilityPublic, config.VisibilityPrivate},
			Include: []string{
				environment.githubOwner + "/" + environment.publicRepo,
				environment.githubOwner + "/" + environment.privateRepo,
			},
		},
		client,
	)
	if err != nil {
		t.Fatalf("create GitHub source: %s", redactLiveE2EError(err, environment))
	}
	repositories, err := source.Discover(ctx)
	if err != nil {
		t.Fatalf("discover E2E repositories: %s", redactLiveE2EError(err, environment))
	}
	assertLiveE2ERepositories(t, repositories, environment)

	targetConfig := config.TargetConfig{
		Name:      "live-e2e",
		Provider:  config.ProviderGitLab,
		URL:       environment.gitlabURL,
		Namespace: environment.gitlabNamespace,
		TokenEnv:  liveE2ERuntimeGitLabEnv,
	}
	target, err := gitlab.NewTarget(targetConfig, nil)
	if err != nil {
		t.Fatalf("create GitLab target: %s", redactLiveE2EError(err, environment))
	}
	assertLiveE2ETargetsAreMissing(t, target, repositories, environment)

	configPath := writeLiveE2EConfig(t, environment, targetConfig)
	assertLiveE2ECommand(t, []string{"check", "--config", configPath}, exitOK, environment)
	assertLiveE2ECommand(t, []string{"sync", "--once", "--config", configPath}, exitOK, environment)

	statusCode, statusOutput, statusErrorOutput := runLiveE2ECommand([]string{"status", "--json", "--config", configPath})
	assertLiveE2ENoCredentialLeak(t, statusOutput+statusErrorOutput, environment)
	if statusCode != exitOK {
		t.Fatalf("status returned exit code %d: stdout=%q stderr=%q", statusCode, statusOutput, statusErrorOutput)
	}
	var report status.Report
	if err := json.Unmarshal([]byte(statusOutput), &report); err != nil {
		t.Fatalf("decode status JSON: %s; output=%q", redactLiveE2EError(err, environment), statusOutput)
	}
	if report.Summary.Total != len(repositories) || report.Summary.Healthy != len(repositories) || report.HasProblems() {
		t.Fatalf("status summary = %#v, want %d healthy repositories", report.Summary, len(repositories))
	}

	assertLiveE2ERefs(t, ctx, target, repositories, environment)
}

func loadLiveE2EEnvironment(t *testing.T) liveE2EEnvironment {
	t.Helper()
	if os.Getenv(liveE2EEnabledEnv) != "1" {
		t.Skipf("set %s=1 to run the live GitHub/GitLab acceptance test", liveE2EEnabledEnv)
	}

	environment := liveE2EEnvironment{
		githubToken:     requiredLiveE2EEnv(t, liveE2EGitHubTokenEnv, false),
		gitlabToken:     requiredLiveE2EEnv(t, liveE2EGitLabTokenEnv, false),
		githubOwner:     requiredLiveE2EEnv(t, liveE2EGitHubOwnerEnv, true),
		publicRepo:      requiredLiveE2EEnv(t, liveE2EPublicRepoEnv, true),
		privateRepo:     requiredLiveE2EEnv(t, liveE2EPrivateRepoEnv, true),
		gitlabURL:       requiredLiveE2EEnv(t, liveE2EGitLabURLEnv, true),
		gitlabNamespace: requiredLiveE2EEnv(t, liveE2EGitLabNamespaceEnv, true),
		expectedBranch:  optionalLiveE2EEnv(liveE2EBranchEnv, "main"),
		expectedTag:     optionalLiveE2EEnv(liveE2ETagEnv, "e2e-v1"),
	}
	if environment.publicRepo == environment.privateRepo {
		t.Fatalf("%s and %s must name different repositories", liveE2EPublicRepoEnv, liveE2EPrivateRepoEnv)
	}
	return environment
}

func requiredLiveE2EEnv(t *testing.T, name string, trim bool) string {
	t.Helper()
	value := os.Getenv(name)
	if trim {
		value = strings.TrimSpace(value)
	}
	if value == "" {
		t.Fatalf("%s must be set when %s=1", name, liveE2EEnabledEnv)
	}
	return value
}

func optionalLiveE2EEnv(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func assertLiveE2ERepositories(t *testing.T, repositories []provider.Repository, environment liveE2EEnvironment) {
	t.Helper()
	want := map[string]provider.Visibility{
		environment.githubOwner + "/" + environment.publicRepo:  provider.VisibilityPublic,
		environment.githubOwner + "/" + environment.privateRepo: provider.VisibilityPrivate,
	}
	if len(repositories) != len(want) {
		t.Fatalf("discovered %d repositories, want exactly %d from include filter", len(repositories), len(want))
	}
	for _, repository := range repositories {
		expectedVisibility, ok := want[repository.FullName]
		if !ok {
			t.Fatalf("discovered unexpected repository %q", repository.FullName)
		}
		if repository.Visibility != expectedVisibility {
			t.Fatalf("repository %q visibility = %q, want %q", repository.FullName, repository.Visibility, expectedVisibility)
		}
	}
}

func assertLiveE2ETargetsAreMissing(t *testing.T, target *gitlab.Target, repositories []provider.Repository, environment liveE2EEnvironment) {
	t.Helper()
	for _, repository := range repositories {
		_, err := target.LookupRepository(context.Background(), repository)
		if err == nil {
			t.Fatalf("target project %q already exists; use a clean GitLab namespace so auto-provisioning is exercised", repository.FullName)
		}
		var notFound *gitlab.ProjectNotFoundError
		if !errors.As(err, &notFound) {
			t.Fatalf("lookup target project %q: %s", repository.FullName, redactLiveE2EError(err, environment))
		}
	}
}

func writeLiveE2EConfig(t *testing.T, environment liveE2EEnvironment, target config.TargetConfig) string {
	t.Helper()
	cacheDir := filepath.Join(t.TempDir(), "mirrors")
	runtimeConfig := config.Config{
		Source: config.SourceConfig{
			Provider: config.ProviderGitHub,
			Owner:    environment.githubOwner,
			TokenEnv: liveE2ERuntimeGitHubEnv,
		},
		Targets: []config.TargetConfig{target},
		Repositories: config.RepositoryFilter{
			Visibility: []config.Visibility{config.VisibilityPublic, config.VisibilityPrivate},
			Include: []string{
				environment.githubOwner + "/" + environment.publicRepo,
				environment.githubOwner + "/" + environment.privateRepo,
			},
		},
		Sync: config.SyncConfig{
			Interval:    "1m",
			Concurrency: 2,
			Prune:       true,
			Verify:      true,
			CacheDir:    cacheDir,
		},
	}
	data, err := yaml.Marshal(runtimeConfig)
	if err != nil {
		t.Fatalf("marshal live E2E config: %s", redactLiveE2EError(err, environment))
	}
	path := filepath.Join(t.TempDir(), "repolica.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write live E2E config: %s", redactLiveE2EError(err, environment))
	}
	return path
}

func assertLiveE2ECommand(t *testing.T, args []string, wantCode int, environment liveE2EEnvironment) {
	t.Helper()
	code, stdout, stderr := runLiveE2ECommand(args)
	assertLiveE2ENoCredentialLeak(t, stdout+stderr, environment)
	if code != wantCode {
		t.Fatalf("repolica %s returned exit code %d, want %d: stdout=%q stderr=%q", strings.Join(args, " "), code, wantCode, stdout, stderr)
	}
}

func runLiveE2ECommand(args []string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func assertLiveE2ERefs(t *testing.T, ctx context.Context, target *gitlab.Target, repositories []provider.Repository, environment liveE2EEnvironment) {
	t.Helper()
	verifier, err := verify.NewVerifier(verify.VerifierConfig{Concurrency: 2})
	if err != nil {
		t.Fatalf("create E2E verifier: %s", redactLiveE2EError(err, environment))
	}
	for _, repository := range repositories {
		targetRepository, err := target.LookupRepository(ctx, repository)
		if err != nil {
			t.Fatalf("lookup created target project %q: %s", repository.FullName, redactLiveE2EError(err, environment))
		}
		result := verifier.Verify(ctx, verify.Request{
			Repository: repository,
			Target:     targetRepository,
			TargetName: "live-e2e",
			SourceCredentials: mirror.Credentials{
				Username: "x-access-token",
				Password: environment.githubToken,
			},
			TargetCredentials: mirror.Credentials{
				Username: "oauth2",
				Password: environment.gitlabToken,
			},
		})
		if result.Status.State != status.StateHealthy {
			t.Fatalf("repository %q verification state = %q, want healthy: %s", repository.FullName, result.Status.State, redactLiveE2EError(errors.New(result.Status.Error), environment))
		}
		branchRef := "refs/heads/" + environment.expectedBranch
		if result.SourceRefs[branchRef] == "" || result.TargetRefs[branchRef] != result.SourceRefs[branchRef] {
			t.Fatalf("repository %q branch ref %q did not match after sync", repository.FullName, branchRef)
		}
		tagRef := "refs/tags/" + environment.expectedTag
		if result.SourceRefs[tagRef] == "" || result.TargetRefs[tagRef] != result.SourceRefs[tagRef] {
			t.Fatalf("repository %q tag ref %q did not match after sync", repository.FullName, tagRef)
		}
	}
}

func assertLiveE2ENoCredentialLeak(t *testing.T, output string, environment liveE2EEnvironment) {
	t.Helper()
	for _, secret := range []string{environment.githubToken, environment.gitlabToken} {
		if secret != "" && strings.Contains(output, secret) {
			t.Fatal("live E2E output contained a configured credential")
		}
	}
}

func redactLiveE2EError(err error, environment liveE2EEnvironment) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	for _, secret := range []string{environment.githubToken, environment.gitlabToken} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	return message
}
