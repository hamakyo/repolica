package verify

import (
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
)

func TestVerifyClassifiesHealthyBehindDivergedAndMissing(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*testRepos)
		state  status.State
	}{
		{name: "healthy", state: status.StateHealthy},
		{
			name:  "behind",
			state: status.StateBehind,
			mutate: func(repositories *testRepos) {
				writeVerifyFile(t, filepath.Join(repositories.work, "README.md"), "source update\n")
				gitRun(t, "", "-C", repositories.work, "add", "README.md")
				gitRun(t, "", "-C", repositories.work, "commit", "-m", "source update")
				gitRun(t, "", "-C", repositories.work, "push", "source", "main")
			},
		},
		{
			name:  "diverged",
			state: status.StateDiverged,
			mutate: func(repositories *testRepos) {
				targetWork := filepath.Join(filepath.Dir(repositories.target), "target-work")
				gitRun(t, "", "clone", repositories.target, targetWork)
				gitRun(t, "", "-C", targetWork, "config", "user.name", "Repolica Verify Test")
				gitRun(t, "", "-C", targetWork, "config", "user.email", "verify@example.invalid")
				writeVerifyFile(t, filepath.Join(targetWork, "target.txt"), "target update\n")
				gitRun(t, "", "-C", targetWork, "add", "target.txt")
				gitRun(t, "", "-C", targetWork, "commit", "-m", "target update")
				gitRun(t, "", "-C", targetWork, "push", "origin", "main")
			},
		},
		{
			name:  "missing ref",
			state: status.StateBehind,
			mutate: func(repositories *testRepos) {
				gitRun(t, "", "-C", repositories.work, "checkout", "-b", "feature")
				writeVerifyFile(t, filepath.Join(repositories.work, "feature.txt"), "feature\n")
				gitRun(t, "", "-C", repositories.work, "add", "feature.txt")
				gitRun(t, "", "-C", repositories.work, "commit", "-m", "feature")
				gitRun(t, "", "-C", repositories.work, "push", "source", "feature")
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repositories := setupTestRepos(t)
			if testCase.mutate != nil {
				testCase.mutate(repositories)
			}
			verifier, err := NewVerifier(VerifierConfig{Concurrency: 1})
			if err != nil {
				t.Fatalf("NewVerifier() error = %v", err)
			}
			result := verifier.Verify(context.Background(), verificationRequest(repositories))
			if result.Status.State != testCase.state {
				t.Fatalf("Verify() state = %q, want %q; result = %#v", result.Status.State, testCase.state, result)
			}
			if result.Status.Error != "" {
				t.Fatalf("Verify() error = %q, want empty", result.Status.Error)
			}
		})
	}
}

func TestVerifyReportsMissingTargetAsBehind(t *testing.T) {
	repositories := setupTestRepos(t)
	verifier, err := NewVerifier(VerifierConfig{Concurrency: 1})
	if err != nil {
		t.Fatalf("NewVerifier() error = %v", err)
	}
	request := verificationRequest(repositories)
	request.Target = provider.TargetRepository{}
	request.TargetMissing = true
	result := verifier.Verify(context.Background(), request)
	if result.Status.State != status.StateBehind || result.Status.SourceRefs != 1 || result.Status.TargetRefs != 0 {
		t.Fatalf("Verify() status = %#v, want missing target as behind", result.Status)
	}
	if !strings.Contains(result.Status.Error, "missing") {
		t.Fatalf("Verify() error = %q, want missing target detail", result.Status.Error)
	}
}

func TestVerifyTreatsMatchingTagAsHealthy(t *testing.T) {
	repositories := setupTestRepos(t)
	gitRun(t, "", "-C", repositories.work, "tag", "v1.0.0")
	gitRun(t, "", "-C", repositories.work, "push", "source", "refs/tags/v1.0.0")
	gitRun(t, "", "-C", repositories.work, "push", "target", "refs/tags/v1.0.0")

	verifier, err := NewVerifier(VerifierConfig{Concurrency: 1})
	if err != nil {
		t.Fatalf("NewVerifier() error = %v", err)
	}
	result := verifier.Verify(context.Background(), verificationRequest(repositories))
	if result.Status.State != status.StateHealthy || result.Status.SourceRefs != 2 || result.Status.TargetRefs != 2 {
		t.Fatalf("Verify() status = %#v, want matching branch and tag refs to be healthy", result.Status)
	}
}

func TestVerifyClassifiesTransportErrorWithoutLeakingCredentials(t *testing.T) {
	verifier, err := NewVerifier(VerifierConfig{
		Concurrency: 1,
		Runner:      failingRunner{},
	})
	if err != nil {
		t.Fatalf("NewVerifier() error = %v", err)
	}
	result := verifier.Verify(context.Background(), Request{
		Repository: provider.Repository{FullName: "octocat/repo", FetchURL: "source"},
		Target:     provider.TargetRepository{FullName: "group/repo", PushURL: "target"},
		SourceCredentials: mirror.Credentials{
			Username: "x-access-token",
			Password: "secret-token",
		},
	})
	if result.Status.State != status.StateError {
		t.Fatalf("Verify() state = %q, want error", result.Status.State)
	}
	if strings.Contains(result.Status.Error, "secret-token") {
		t.Fatalf("Verify() leaked credential: %q", result.Status.Error)
	}
}

func TestParseRefs(t *testing.T) {
	refs, err := ParseRefs("abc refs/heads/main\ndef refs/tags/v1\n")
	if err != nil {
		t.Fatalf("ParseRefs() error = %v", err)
	}
	if refs["refs/heads/main"] != "abc" || refs["refs/tags/v1"] != "def" {
		t.Fatalf("ParseRefs() = %#v, want branch and tag refs", refs)
	}
	if _, err := ParseRefs("invalid output"); err == nil {
		t.Fatal("ParseRefs() error = nil, want malformed output error")
	}
}

type testRepos struct {
	source string
	target string
	work   string
}

func setupTestRepos(t *testing.T) *testRepos {
	t.Helper()
	directory := t.TempDir()
	repositories := &testRepos{
		source: filepath.Join(directory, "source.git"),
		target: filepath.Join(directory, "target.git"),
		work:   filepath.Join(directory, "work"),
	}
	gitRun(t, "", "init", "--bare", repositories.source)
	gitRun(t, "", "init", "--bare", repositories.target)
	gitRun(t, "", "init", repositories.work)
	gitRun(t, "", "-C", repositories.work, "config", "user.name", "Repolica Verify Test")
	gitRun(t, "", "-C", repositories.work, "config", "user.email", "verify@example.invalid")
	gitRun(t, "", "-C", repositories.work, "checkout", "-b", "main")
	writeVerifyFile(t, filepath.Join(repositories.work, "README.md"), "initial\n")
	gitRun(t, "", "-C", repositories.work, "add", "README.md")
	gitRun(t, "", "-C", repositories.work, "commit", "-m", "initial")
	gitRun(t, "", "-C", repositories.work, "remote", "add", "source", repositories.source)
	gitRun(t, "", "-C", repositories.work, "remote", "add", "target", repositories.target)
	gitRun(t, "", "-C", repositories.work, "push", "source", "main")
	gitRun(t, "", "-C", repositories.work, "push", "target", "main")
	gitRun(t, "", "--git-dir", repositories.source, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRun(t, "", "--git-dir", repositories.target, "symbolic-ref", "HEAD", "refs/heads/main")
	return repositories
}

func verificationRequest(repositories *testRepos) Request {
	return Request{
		Repository: provider.Repository{
			ID:       "source-1",
			Name:     "repo",
			FullName: "octocat/repo",
			FetchURL: repositories.source,
		},
		Target: provider.TargetRepository{
			ID:       "target-1",
			Name:     "repo",
			FullName: "group/repo",
			PushURL:  repositories.target,
		},
		TargetName: "home",
	}
}

type failingRunner struct{}

func (failingRunner) Run(context.Context, string, []string, map[string]string) (mirror.CommandResult, error) {
	return mirror.CommandResult{Stderr: "fatal: secret-token"}, errors.New("git exited with status 1")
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

func writeVerifyFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write test file %q: %v", path, err)
	}
}
