package replication

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/status"
	"github.com/hamakyo/repolica/internal/verify"
)

func TestRunOnceIsolatesTargetProvisioningFailures(t *testing.T) {
	repositories := []provider.Repository{
		{ID: "repo-a", Name: "a", FullName: "octocat/a", FetchURL: "source-a"},
		{ID: "repo-b", Name: "b", FullName: "octocat/b", FetchURL: "source-b"},
	}
	source := fakeSource{repositories: repositories}
	firstTarget := &fakeTarget{name: "home"}
	secondTarget := &fakeTarget{name: "standby", failRepository: "octocat/b"}
	syncer := &fakeSyncer{}
	service, err := NewService(ServiceConfig{
		Source: source,
		SourceCredentials: mirror.Credentials{
			Username: "x-access-token",
			Password: "source-secret",
		},
		Targets: []Target{
			{Name: "home", Adapter: firstTarget, Credentials: mirror.Credentials{Username: "oauth2", Password: "home-secret"}},
			{Name: "standby", Adapter: secondTarget, Credentials: mirror.Credentials{Username: "oauth2", Password: "standby-secret"}},
		},
		Syncer: syncer,
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	report, err := service.RunOnce(context.Background())
	if err == nil {
		t.Fatal("RunOnce() error = nil, want provisioning failure")
	}
	if len(report.Results) != 4 || len(report.Failed()) != 1 {
		t.Fatalf("RunOnce() report = %#v, want four results and one failure", report)
	}
	if len(syncer.requests) != 3 {
		t.Fatalf("sync request count = %d, want three unrelated requests", len(syncer.requests))
	}
	if len(firstTarget.repositories) != 2 || len(secondTarget.repositories) != 2 {
		t.Fatalf("target ensure calls = %#v / %#v, want both repositories attempted", firstTarget.repositories, secondTarget.repositories)
	}
	if syncer.requests[0].SourceCredentials.Password != "source-secret" || syncer.requests[0].TargetCredentials.Password != "home-secret" {
		t.Fatalf("sync credentials were not mapped from service config: %#v", syncer.requests[0])
	}
	if strings.Contains(err.Error(), "source-secret") || strings.Contains(err.Error(), "home-secret") {
		t.Fatalf("RunOnce() leaked credentials: %v", err)
	}
}

func TestWriteHumanReportsRunSummary(t *testing.T) {
	var output bytes.Buffer
	report := Report{Results: []Result{
		{Repository: "octocat/a", Target: "home", Phase: "complete"},
		{Repository: "octocat/b", Target: "home", Phase: "provision", Err: errors.New("target unavailable")},
	}}
	if err := WriteHuman(&output, report); err != nil {
		t.Fatalf("WriteHuman() error = %v", err)
	}
	for _, want := range []string{"Repolica sync", "octocat/a", "target unavailable", "2 repository/target pairs: 1 complete, 1 failed"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output does not contain %q: %s", want, output.String())
		}
	}
}

func TestRunOncePropagatesVerificationFailure(t *testing.T) {
	syncer := &fakeSyncer{}
	service, err := NewService(ServiceConfig{
		Source: fakeSource{repositories: []provider.Repository{{Name: "repo", FullName: "octocat/repo", FetchURL: "source"}}},
		Targets: []Target{{
			Name:        "home",
			Adapter:     &fakeTarget{name: "home"},
			Credentials: mirror.Credentials{Username: "oauth2", Password: "target"},
		}},
		Syncer: syncer,
		Verify: true,
		Verifier: fakeVerifier{report: status.NewReport([]status.RepositoryStatus{{
			Repository: "octocat/repo",
			Target:     "home",
			State:      status.StateBehind,
			Error:      "target ref is older",
		}})},
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	report, err := service.RunOnce(context.Background())
	if err == nil || len(report.Failed()) != 1 {
		t.Fatalf("RunOnce() = %#v, %v; want verification failure", report, err)
	}
	if report.Results[0].Phase != "verify" || !strings.Contains(report.Results[0].Err.Error(), "target ref is older") {
		t.Fatalf("verification result = %#v, want verify phase and detail", report.Results[0])
	}
}

func TestRunOnceUsesMirrorEngineForLocalRepository(t *testing.T) {
	directory := t.TempDir()
	sourcePath := filepath.Join(directory, "source.git")
	targetPath := filepath.Join(directory, "target.git")
	workPath := filepath.Join(directory, "work")
	gitRun(t, "", "init", "--bare", sourcePath)
	gitRun(t, "", "init", "--bare", targetPath)
	gitRun(t, "", "init", workPath)
	gitRun(t, "", "-C", workPath, "config", "user.name", "Repolica Test")
	gitRun(t, "", "-C", workPath, "config", "user.email", "repolica@example.invalid")
	gitRun(t, "", "-C", workPath, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workPath, "README.md"), []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	gitRun(t, "", "-C", workPath, "add", "README.md")
	gitRun(t, "", "-C", workPath, "commit", "-m", "initial")
	gitRun(t, "", "-C", workPath, "remote", "add", "origin", sourcePath)
	gitRun(t, "", "-C", workPath, "push", "origin", "main")

	engine, err := mirror.NewEngine(mirror.EngineConfig{
		CacheDir:    filepath.Join(directory, "cache"),
		Concurrency: 1,
		Prune:       true,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	service, err := NewService(ServiceConfig{
		Source: fakeSource{repositories: []provider.Repository{{
			ID:       "repo-1",
			Name:     "repo",
			FullName: "octocat/repo",
			FetchURL: sourcePath,
		}}},
		Targets: []Target{{Name: "home", Adapter: &fakeTarget{name: "home", pushURL: targetPath}}},
		Syncer:  engine,
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	report, err := service.RunOnce(context.Background())
	if err != nil || len(report.Results) != 1 || report.Results[0].Phase != "complete" {
		t.Fatalf("RunOnce() = %#v, %v; want one complete result", report, err)
	}
	if got := gitRun(t, "", "--git-dir", targetPath, "rev-parse", "refs/heads/main"); strings.TrimSpace(got) == "" {
		t.Fatal("RunOnce() did not mirror main to target")
	}
}

type fakeSource struct {
	repositories []provider.Repository
}

func (s fakeSource) Discover(context.Context) ([]provider.Repository, error) {
	return s.repositories, nil
}

type fakeTarget struct {
	name           string
	failRepository string
	pushURL        string
	repositories   []string
}

func (t *fakeTarget) EnsureRepository(_ context.Context, repository provider.Repository) (provider.TargetRepository, error) {
	t.repositories = append(t.repositories, repository.FullName)
	if repository.FullName == t.failRepository {
		return provider.TargetRepository{}, errors.New("target unavailable")
	}
	pushURL := t.pushURL
	if pushURL == "" {
		pushURL = "target-" + t.name + "-" + repository.Name
	}
	return provider.TargetRepository{
		ID:       t.name + "-" + repository.Name,
		Name:     repository.Name,
		FullName: t.name + "/" + repository.Name,
		PushURL:  pushURL,
	}, nil
}

type fakeSyncer struct {
	requests []mirror.SyncRequest
}

type fakeVerifier struct {
	report status.Report
}

func (v fakeVerifier) VerifyAll(context.Context, []verify.Request) status.Report {
	return v.report
}

func gitRun(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, output)
	}
	return string(output)
}

func (s *fakeSyncer) Sync(_ context.Context, requests []mirror.SyncRequest) (mirror.SyncReport, error) {
	s.requests = append([]mirror.SyncRequest(nil), requests...)
	results := make([]mirror.RepositoryResult, len(requests))
	for index, request := range requests {
		results[index] = mirror.RepositoryResult{
			Repository: request.Repository.FullName,
			Phase:      "complete",
		}
	}
	return mirror.SyncReport{Results: results}, nil
}
