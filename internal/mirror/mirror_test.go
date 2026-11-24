package mirror

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamakyo/repolica/internal/provider"
)

func TestSyncLocalBareMirrorAndPrunesDeletedRefs(t *testing.T) {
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
	writeTestFile(t, filepath.Join(workPath, "README.md"), "initial\n")
	gitRun(t, "", "-C", workPath, "add", "README.md")
	gitRun(t, "", "-C", workPath, "commit", "-m", "initial")
	gitRun(t, "", "-C", workPath, "tag", "v1")
	gitRun(t, "", "-C", workPath, "remote", "add", "origin", sourcePath)
	gitRun(t, "", "-C", workPath, "push", "origin", "main", "--tags")

	gitRun(t, "", "-C", workPath, "checkout", "-b", "feature")
	writeTestFile(t, filepath.Join(workPath, "feature.txt"), "feature\n")
	gitRun(t, "", "-C", workPath, "add", "feature.txt")
	gitRun(t, "", "-C", workPath, "commit", "-m", "feature")
	gitRun(t, "", "-C", workPath, "push", "origin", "feature")
	gitRun(t, "", "-C", workPath, "checkout", "main")

	request := localSyncRequest(sourcePath, targetPath, "repo-1", "octocat/repo")
	engine, err := NewEngine(EngineConfig{
		CacheDir:    filepath.Join(directory, "cache"),
		Concurrency: 2,
		Prune:       true,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	report, err := engine.Sync(context.Background(), []SyncRequest{request})
	if err != nil {
		t.Fatalf("first Sync() error = %v, report = %#v", err, report)
	}
	if len(report.Results) != 1 || report.Results[0].Phase != "complete" {
		t.Fatalf("first Sync() report = %#v, want one complete result", report)
	}
	mainBefore := refValue(t, targetPath, "refs/heads/main")
	if refValue(t, targetPath, "refs/heads/feature") == "" {
		t.Fatal("first Sync() did not push feature branch")
	}
	if refValue(t, targetPath, "refs/tags/v1") == "" {
		t.Fatal("first Sync() did not push tag")
	}
	if got := refValue(t, report.Results[0].MirrorPath, "refs/heads/main"); got != mainBefore {
		t.Fatalf("cached main ref = %q, target main ref = %q", got, mainBefore)
	}

	writeTestFile(t, filepath.Join(workPath, "README.md"), "updated\n")
	gitRun(t, "", "-C", workPath, "add", "README.md")
	gitRun(t, "", "-C", workPath, "commit", "-m", "update")
	gitRun(t, "", "-C", workPath, "push", "origin", "main")
	gitRun(t, "", "-C", workPath, "push", "origin", "--delete", "feature")

	report, err = engine.Sync(context.Background(), []SyncRequest{request})
	if err != nil {
		t.Fatalf("second Sync() error = %v, report = %#v", err, report)
	}
	mainAfter := refValue(t, targetPath, "refs/heads/main")
	if mainAfter == "" || mainAfter == mainBefore {
		t.Fatalf("second Sync() main ref = %q, want updated ref", mainAfter)
	}
	if got := refValue(t, targetPath, "refs/heads/feature"); got != "" {
		t.Fatalf("second Sync() retained deleted feature ref at %q", got)
	}
	if refValue(t, targetPath, "refs/tags/v1") == "" {
		t.Fatal("second Sync() unexpectedly removed existing tag")
	}

	configURL := gitRun(t, "", "--git-dir", report.Results[0].MirrorPath, "config", "--get", "remote."+sourceRemoteName+".url")
	if strings.TrimSpace(configURL) != sourcePath {
		t.Fatalf("cached source URL = %q, want %q", strings.TrimSpace(configURL), sourcePath)
	}
}

func TestSyncIsolatesFailuresAndBoundsConcurrency(t *testing.T) {
	runner := &recordingRunner{failOn: "target-fail"}
	engine, err := NewEngine(EngineConfig{
		CacheDir:    t.TempDir(),
		Concurrency: 2,
		Prune:       false,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	requests := make([]SyncRequest, 0, 6)
	for index := 0; index < 6; index++ {
		targetURL := "target-ok"
		if index == 2 {
			targetURL = "target-fail"
		}
		requests = append(requests, SyncRequest{
			Repository: provider.Repository{
				ID:       "repo-" + string(rune('a'+index)),
				Name:     "repo-" + string(rune('a'+index)),
				FullName: "octocat/repo-" + string(rune('a'+index)),
				FetchURL: "source-ok",
			},
			Target: provider.TargetRepository{PushURL: targetURL},
			TargetCredentials: Credentials{
				Username: "oauth2",
				Password: "target-secret",
			},
		})
	}

	report, err := engine.Sync(context.Background(), requests)
	if err == nil {
		t.Fatal("Sync() error = nil, want aggregate failure")
	}
	if len(report.Results) != len(requests) {
		t.Fatalf("Sync() returned %d results, want %d", len(report.Results), len(requests))
	}
	if got := len(report.Failed()); got != 1 {
		t.Fatalf("Sync() failed result count = %d, want 1", got)
	}
	if strings.Contains(err.Error(), "target-secret") {
		t.Fatalf("Sync() error leaked credential: %v", err)
	}
	if got := atomic.LoadInt32(&runner.maxActive); got > 2 {
		t.Fatalf("maximum concurrent Git commands = %d, want at most 2", got)
	}
	for _, result := range report.Results {
		if result.Err == nil && result.Phase != "complete" {
			t.Errorf("successful result = %#v, want complete phase", result)
		}
	}
}

func TestSyncRejectsEmbeddedCredentialsBeforeRunningGit(t *testing.T) {
	for name, sourceURL := range map[string]string{
		"password":      "https://user:source-secret@example.com/repo.git",
		"username-only": "https://source-secret@example.com/repo.git",
	} {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{}
			engine, err := NewEngine(EngineConfig{
				CacheDir:    t.TempDir(),
				Concurrency: 1,
				Prune:       true,
				Runner:      runner,
			})
			if err != nil {
				t.Fatalf("NewEngine() error = %v", err)
			}

			request := localSyncRequest(sourceURL, "target", "repo-1", "octocat/repo")
			report, err := engine.Sync(context.Background(), []SyncRequest{request})
			if err == nil {
				t.Fatal("Sync() error = nil, want embedded credential error")
			}
			if strings.Contains(err.Error(), "source-secret") {
				t.Fatalf("Sync() error leaked embedded credential: %v", err)
			}
			if len(runner.calls) != 0 {
				t.Fatalf("Git command count = %d, want 0 for invalid request", len(runner.calls))
			}
			if len(report.Failed()) != 1 || report.Results[0].Phase != "validate" {
				t.Fatalf("Sync() report = %#v, want validation failure", report)
			}
		})
	}
}

func TestNewEngineValidatesConfiguration(t *testing.T) {
	if _, err := NewEngine(EngineConfig{Concurrency: 1}); err == nil {
		t.Fatal("NewEngine() error = nil, want missing cache directory error")
	}
	if _, err := NewEngine(EngineConfig{CacheDir: t.TempDir(), Concurrency: 0}); err == nil {
		t.Fatal("NewEngine() error = nil, want concurrency validation error")
	}
}

func TestValidatedRemoteURLAllowsCredentialFreeSSHRemotes(t *testing.T) {
	for _, remote := range []string{
		"git@gitlab.example.com:group/repo.git",
		"ssh://git@gitlab.example.com/group/repo.git",
		"/tmp/repo.git",
		"file:///tmp/repo.git",
	} {
		if got, err := validatedRemoteURL(remote, "source"); err != nil || got != remote {
			t.Errorf("validatedRemoteURL(%q) = %q, %v; want unchanged URL", remote, got, err)
		}
	}
	if _, err := validatedRemoteURL("git:secret@gitlab.example.com:group/repo.git", "source"); err == nil {
		t.Fatal("validatedRemoteURL() error = nil, want embedded credential rejection")
	}
}

func TestSyncWithoutPruneUsesNonDeletingRefspec(t *testing.T) {
	runner := &recordingRunner{}
	engine, err := NewEngine(EngineConfig{
		CacheDir:    t.TempDir(),
		Concurrency: 1,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	if _, err := engine.Sync(context.Background(), []SyncRequest{localSyncRequest("source", "target", "repo-1", "octocat/repo")}); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	var pushArgs []string
	for _, call := range runner.calls {
		if containsArg(call.Args, "push") {
			pushArgs = call.Args
		}
	}
	if len(pushArgs) == 0 {
		t.Fatal("recorded Git commands contain no push command")
	}
	if containsArg(pushArgs, "--mirror") {
		t.Fatalf("push command = %v, must not use --mirror when pruning is disabled", pushArgs)
	}
	if !containsArg(pushArgs, allRefsRefspec) {
		t.Fatalf("push command = %v, want all-ref refspec", pushArgs)
	}
}

type recordedCall struct {
	Args []string
	Env  map[string]string
}

type recordingRunner struct {
	mu        sync.Mutex
	calls     []recordedCall
	failOn    string
	active    int32
	maxActive int32
}

func (r *recordingRunner) Run(_ context.Context, _ string, args []string, environment map[string]string) (CommandResult, error) {
	environmentCopy := make(map[string]string, len(environment))
	for key, value := range environment {
		environmentCopy[key] = value
	}
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{Args: append([]string(nil), args...), Env: environmentCopy})
	r.mu.Unlock()

	active := atomic.AddInt32(&r.active, 1)
	for {
		current := atomic.LoadInt32(&r.maxActive)
		if active <= current || atomic.CompareAndSwapInt32(&r.maxActive, current, active) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	atomic.AddInt32(&r.active, -1)

	if containsArg(args, r.failOn) {
		return CommandResult{Stderr: "fatal: target-secret"}, errors.New("git exited with status 1")
	}
	return CommandResult{Stdout: "true\n"}, nil
}

func localSyncRequest(sourceURL, targetURL, id, fullName string) SyncRequest {
	name := fullName[strings.LastIndex(fullName, "/")+1:]
	return SyncRequest{
		Repository: provider.Repository{
			ID:       id,
			Name:     name,
			FullName: fullName,
			FetchURL: sourceURL,
		},
		Target: provider.TargetRepository{
			ID:       "target-" + id,
			Name:     name,
			FullName: "group/" + name,
			PushURL:  targetURL,
		},
	}
}

func containsArg(args []string, wanted string) bool {
	for _, arg := range args {
		if arg == wanted {
			return true
		}
	}
	return false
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

func refValue(t *testing.T, repositoryPath, ref string) string {
	t.Helper()
	command := exec.Command("git", "--git-dir", repositoryPath, "rev-parse", "--verify", ref)
	output, err := command.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write test file %q: %v", path, err)
	}
}

func TestMaybeRunAskPass(t *testing.T) {
	t.Setenv(askPassModeEnv, "")
	var out bytes.Buffer
	if MaybeRunAskPass([]string{"Username for 'https://github.com':"}, &out) {
		t.Fatal("MaybeRunAskPass() = true when mode env is unset, want false")
	}

	t.Setenv(askPassModeEnv, "1")
	t.Setenv(askPassUsernameEnv, "x-access-token")
	t.Setenv(askPassPasswordEnv, "super-secret")

	out.Reset()
	if !MaybeRunAskPass([]string{"Username for 'https://github.com':"}, &out) {
		t.Fatal("MaybeRunAskPass() = false for username prompt, want true")
	}
	if got := out.String(); got != "x-access-token\n" {
		t.Fatalf("username output = %q, want %q", got, "x-access-token\n")
	}

	out.Reset()
	if !MaybeRunAskPass([]string{"Password for 'https://x-access-token@github.com':"}, &out) {
		t.Fatal("MaybeRunAskPass() = false for password prompt, want true")
	}
	if got := out.String(); got != "super-secret\n" {
		t.Fatalf("password output = %q, want %q", got, "super-secret\n")
	}
}

func TestRuntimeCredentialsSelfAskPassUsesExecutableWithoutTempFiles(t *testing.T) {
	selfAskPassMu.Lock()
	previous := selfAskPassExecutable
	selfAskPassMu.Unlock()
	t.Cleanup(func() {
		selfAskPassMu.Lock()
		selfAskPassExecutable = previous
		selfAskPassMu.Unlock()
	})

	if err := EnableSelfAskPass(); err != nil {
		t.Fatalf("EnableSelfAskPass() error = %v", err)
	}
	wantExecutable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}

	runtimeCreds, err := NewRuntimeCredentials(Credentials{
		Username: "oauth2",
		Password: "target-secret",
	})
	if err != nil {
		t.Fatalf("NewRuntimeCredentials() error = %v", err)
	}
	defer runtimeCreds.Close()

	if runtimeCreds.askPass.directory != "" {
		t.Fatalf("askPass.directory = %q, want empty when self-askpass is enabled", runtimeCreds.askPass.directory)
	}
	env := runtimeCreds.Environment()
	if got := env["GIT_ASKPASS"]; got != wantExecutable {
		t.Fatalf("GIT_ASKPASS = %q, want %q", got, wantExecutable)
	}
	if got := env[askPassModeEnv]; got != "1" {
		t.Fatalf("%s = %q, want %q", askPassModeEnv, got, "1")
	}
	if got := env[askPassUsernameEnv]; got != "oauth2" {
		t.Fatalf("%s = %q, want %q", askPassUsernameEnv, got, "oauth2")
	}
	if got := env[askPassPasswordEnv]; got != "target-secret" {
		t.Fatalf("%s = %q, want %q", askPassPasswordEnv, got, "target-secret")
	}
}
