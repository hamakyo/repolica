// Package mirror owns local bare mirror state and one-way Git transport.
//
// The engine accepts provider-neutral repository descriptors and runtime
// credentials. It does not know how a provider discovers or provisions a
// repository, and it never stores credentials in a Git remote URL.
package mirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/hamakyo/repolica/internal/provider"
)

const (
	sourceRemoteName = "repolica-source"
	allRefsRefspec   = "+refs/*:refs/*"
	maxOutputSize    = 8 * 1024
)

// CommandResult contains the output from one Git command. Output is kept
// separate from errors so callers can inspect it without exposing command
// arguments, which may contain remote URLs.
type CommandResult struct {
	Stdout string
	Stderr string
}

// CommandRunner executes the system Git command. The engine supplies
// additional environment variables for runtime-only credentials and askpass
// configuration; implementations must not persist them.
type CommandRunner interface {
	Run(context.Context, string, []string, map[string]string) (CommandResult, error)
}

// ExecRunner invokes the system git executable. Path may be left empty to
// resolve git through PATH.
type ExecRunner struct {
	Path string
}

// Run executes Git with separate arguments and a temporary environment
// overlay. Arguments are never passed through a shell.
func (r ExecRunner) Run(ctx context.Context, directory string, args []string, environment map[string]string) (CommandResult, error) {
	path := r.Path
	if path == "" {
		path = "git"
	}
	command := exec.CommandContext(ctx, path, args...)
	command.Dir = directory
	command.Env = mergedEnvironment(environment)

	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	return CommandResult{Stdout: stdout.String(), Stderr: stderr.String()}, err
}

// Credentials are supplied only for the lifetime of a Git operation. Values
// are passed through environment variables to a temporary askpass helper and
// are never written into a remote URL or Git config.
type Credentials struct {
	Username string
	Password string
}

func (c Credentials) empty() bool {
	return c.Username == "" && c.Password == ""
}

func (c Credentials) valid(label string) error {
	if c.empty() {
		return nil
	}
	if c.Username == "" || c.Password == "" {
		return fmt.Errorf("%s credentials require both username and password", label)
	}
	return nil
}

// RuntimeCredentials prepares a temporary askpass environment for one or
// more Git commands. The helper contains no secret; values are supplied only
// through the command environment and are removed when Close is called.
type RuntimeCredentials struct {
	credentials Credentials
	askPass     *askPass
}

// NewRuntimeCredentials creates a runtime-only Git credential environment.
func NewRuntimeCredentials(credentials Credentials) (*RuntimeCredentials, error) {
	if err := credentials.valid("runtime"); err != nil {
		return nil, err
	}
	askPass, err := newAskPass(credentials)
	if err != nil {
		return nil, err
	}
	return &RuntimeCredentials{credentials: credentials, askPass: askPass}, nil
}

// Environment returns the environment overlay for Git commands.
func (c *RuntimeCredentials) Environment() map[string]string {
	if c == nil {
		return map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	}
	return c.askPass.environment(c.credentials)
}

// Close removes the temporary credential helper.
func (c *RuntimeCredentials) Close() {
	if c == nil || c.askPass == nil {
		return
	}
	c.askPass.Close()
}

// SyncRequest pairs a source repository with its already-provisioned target.
// Provider adapters remain responsible for producing these descriptors.
type SyncRequest struct {
	Repository        provider.Repository
	Target            provider.TargetRepository
	SourceCredentials Credentials
	TargetCredentials Credentials
}

// EngineConfig controls the local mirror cache and transport behavior.
type EngineConfig struct {
	CacheDir    string
	Concurrency int
	Prune       bool
	Runner      CommandRunner
}

// Engine synchronizes one-way Git mirrors. An Engine can be reused for
// multiple runs; the cache directory is created lazily by Sync.
type Engine struct {
	cacheDir    string
	concurrency int
	prune       bool
	runner      CommandRunner
	lockMu      sync.Mutex
	locks       map[string]*sync.Mutex
}

// NewEngine validates configuration and returns a reusable mirror engine.
func NewEngine(config EngineConfig) (*Engine, error) {
	cacheDir := strings.TrimSpace(config.CacheDir)
	if cacheDir == "" {
		return nil, fmt.Errorf("mirror cache directory is required")
	}
	absoluteCacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, fmt.Errorf("resolve mirror cache directory: %w", err)
	}
	if config.Concurrency < 1 {
		return nil, fmt.Errorf("mirror concurrency must be at least 1, got %d", config.Concurrency)
	}
	runner := config.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Engine{
		cacheDir:    absoluteCacheDir,
		concurrency: config.Concurrency,
		prune:       config.Prune,
		runner:      runner,
		locks:       make(map[string]*sync.Mutex),
	}, nil
}

// RepositoryResult records the independent outcome for one repository.
// Err is nil for a successful synchronization.
type RepositoryResult struct {
	Repository string
	MirrorPath string
	Phase      string
	Err        error
}

// SyncReport preserves every per-repository result, including successes that
// completed after another repository failed.
type SyncReport struct {
	Results []RepositoryResult
}

// Failed returns a copy of the failed repository results.
func (r SyncReport) Failed() []RepositoryResult {
	failed := make([]RepositoryResult, 0)
	for _, result := range r.Results {
		if result.Err != nil {
			failed = append(failed, result)
		}
	}
	return failed
}

// AggregateError returns one actionable error when one or more repositories
// failed, while leaving the complete report available to the caller.
func (r SyncReport) AggregateError() error {
	failed := r.Failed()
	if len(failed) == 0 {
		return nil
	}
	return &BatchError{Failures: failed}
}

// BatchError summarizes independent repository failures.
type BatchError struct {
	Failures []RepositoryResult
}

func (e *BatchError) Error() string {
	if len(e.Failures) == 0 {
		return "mirror synchronization failed"
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "%d repository synchronization(s) failed", len(e.Failures))
	for _, failure := range e.Failures {
		fmt.Fprintf(&builder, "\n- %s: %v", failure.Repository, failure.Err)
	}
	return builder.String()
}

// Sync runs requests with at most configured concurrency. A failure in one
// request is recorded and does not prevent unrelated requests from running.
func (e *Engine) Sync(ctx context.Context, requests []SyncRequest) (SyncReport, error) {
	if ctx == nil {
		return SyncReport{}, fmt.Errorf("mirror sync requires a non-nil context")
	}
	if err := os.MkdirAll(e.cacheDir, 0o700); err != nil {
		return SyncReport{}, fmt.Errorf("create mirror cache directory: %w", err)
	}

	report := SyncReport{Results: make([]RepositoryResult, len(requests))}
	if len(requests) == 0 {
		return report, nil
	}

	type job struct {
		index   int
		request SyncRequest
	}
	jobs := make(chan job)
	workers := e.concurrency
	if workers > len(requests) {
		workers = len(requests)
	}

	var waitGroup sync.WaitGroup
	waitGroup.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer waitGroup.Done()
			for item := range jobs {
				report.Results[item.index] = e.syncOne(ctx, item.request)
			}
		}()
	}

	for index, request := range requests {
		select {
		case jobs <- job{index: index, request: request}:
		case <-ctx.Done():
			report.Results[index] = RepositoryResult{
				Repository: repositoryName(request.Repository),
				Phase:      "queue",
				Err:        newSyncError(repositoryName(request.Repository), "queue", ctx.Err()),
			}
		}
	}
	close(jobs)
	waitGroup.Wait()

	return report, report.AggregateError()
}

func (e *Engine) syncOne(ctx context.Context, request SyncRequest) RepositoryResult {
	result := RepositoryResult{Repository: repositoryName(request.Repository)}
	if err := ctx.Err(); err != nil {
		return failedResult(result, "validate", err)
	}
	if err := validateRequest(request); err != nil {
		return failedResult(result, "validate", err)
	}

	mirrorPath := e.mirrorPath(request.Repository)
	result.MirrorPath = mirrorPath
	lock := e.mirrorLock(mirrorPath)
	lock.Lock()
	defer lock.Unlock()

	if err := e.ensureMirror(ctx, result.Repository, mirrorPath); err != nil {
		return failedResult(result, "initialize mirror", err)
	}

	sourceURL, _ := validatedRemoteURL(request.Repository.FetchURL, "source")
	targetURL, _ := validatedRemoteURL(request.Target.PushURL, "target")

	if _, err := e.run(ctx, result.Repository, "configure source", gitDirArgs(mirrorPath,
		"config", "remote."+sourceRemoteName+".url", sourceURL), nil, []string{sourceURL}); err != nil {
		return failedResult(result, "configure source", err)
	}
	if _, err := e.run(ctx, result.Repository, "configure source", gitDirArgs(mirrorPath,
		"config", "remote."+sourceRemoteName+".fetch", allRefsRefspec), nil, nil); err != nil {
		return failedResult(result, "configure source", err)
	}

	sourceAskPass, err := newAskPass(request.SourceCredentials)
	if err != nil {
		return failedResult(result, "fetch source", err)
	}
	defer sourceAskPass.Close()
	targetAskPass, err := newAskPass(request.TargetCredentials)
	if err != nil {
		return failedResult(result, "push target", err)
	}
	defer targetAskPass.Close()

	fetchArgs := gitDirArgs(mirrorPath, "fetch")
	if e.prune {
		fetchArgs = append(fetchArgs, "--prune")
	}
	fetchArgs = append(fetchArgs, sourceRemoteName)
	if _, err := e.run(ctx, result.Repository, "fetch source", fetchArgs,
		sourceAskPass.environment(request.SourceCredentials), []string{sourceURL, request.SourceCredentials.Username, request.SourceCredentials.Password}); err != nil {
		return failedResult(result, "fetch source", err)
	}

	pushArgs := gitDirArgs(mirrorPath, "push")
	if e.prune {
		pushArgs = append(pushArgs, "--mirror", targetURL)
	} else {
		pushArgs = append(pushArgs, "--force", targetURL, allRefsRefspec)
	}
	if _, err := e.run(ctx, result.Repository, "push target", pushArgs,
		targetAskPass.environment(request.TargetCredentials), []string{targetURL, request.TargetCredentials.Username, request.TargetCredentials.Password}); err != nil {
		return failedResult(result, "push target", err)
	}

	result.Phase = "complete"
	return result
}

func (e *Engine) ensureMirror(ctx context.Context, repository, mirrorPath string) error {
	info, err := os.Stat(mirrorPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(mirrorPath), 0o700); err != nil {
			return fmt.Errorf("create mirror parent: %w", err)
		}
		_, err := e.run(ctx, repository, "initialize mirror", []string{"init", "--bare", mirrorPath}, nil, nil)
		return err
	case err != nil:
		return fmt.Errorf("inspect mirror cache: %w", err)
	case !info.IsDir():
		return fmt.Errorf("mirror cache path is not a directory")
	}

	if _, err := os.Stat(filepath.Join(mirrorPath, "config")); err != nil {
		return fmt.Errorf("mirror cache path is not a bare Git repository")
	}
	result, err := e.run(ctx, repository, "validate mirror", gitDirArgs(mirrorPath, "rev-parse", "--is-bare-repository"), nil, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(result.Stdout) != "true" {
		return fmt.Errorf("mirror cache path is not a bare Git repository")
	}
	return nil
}

func (e *Engine) run(ctx context.Context, repository, operation string, args []string, environment map[string]string, sensitive []string) (CommandResult, error) {
	return RunCommand(ctx, e.runner, operation, args, environment, sensitive)
}

// RunCommand executes one Git command through runner and sanitizes its error
// output. It is shared by verification so all Git operations use the same
// credential and redaction boundary.
func RunCommand(ctx context.Context, runner CommandRunner, operation string, args []string, environment map[string]string, sensitive []string) (CommandResult, error) {
	if ctx == nil {
		return CommandResult{}, fmt.Errorf("git command requires a non-nil context")
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	result, err := runner.Run(ctx, "", args, environment)
	if err == nil {
		return result, nil
	}
	message := result.Stderr
	if strings.TrimSpace(message) == "" {
		message = result.Stdout
	}
	if strings.TrimSpace(message) == "" {
		message = err.Error()
	}
	message = redactAndLimit(message, sensitive)
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	return result, &CommandError{Operation: operation, Message: message, Cause: err}
}

// CommandError deliberately excludes Git command arguments. Remote URLs and
// runtime credentials therefore cannot leak through normal command errors.
type CommandError struct {
	Operation string
	Message   string
	Cause     error
}

func (e *CommandError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("git command failed during %s", e.Operation)
	}
	return fmt.Sprintf("git command failed during %s: %s", e.Operation, e.Message)
}

func (e *CommandError) Unwrap() error { return e.Cause }

type syncError struct {
	repository string
	phase      string
	err        error
}

func newSyncError(repository, phase string, err error) error {
	return &syncError{repository: repository, phase: phase, err: err}
}

func (e *syncError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("repository %q failed during %s", e.repository, e.phase)
	}
	return fmt.Sprintf("repository %q failed during %s: %v", e.repository, e.phase, e.err)
}

func (e *syncError) Unwrap() error { return e.err }

func failedResult(result RepositoryResult, phase string, err error) RepositoryResult {
	result.Phase = phase
	result.Err = newSyncError(result.Repository, phase, err)
	return result
}

func validateRequest(request SyncRequest) error {
	if strings.TrimSpace(repositoryName(request.Repository)) == "" {
		return fmt.Errorf("source repository identity is required")
	}
	if _, err := validatedRemoteURL(request.Repository.FetchURL, "source"); err != nil {
		return err
	}
	if _, err := validatedRemoteURL(request.Target.PushURL, "target"); err != nil {
		return err
	}
	if err := request.SourceCredentials.valid("source"); err != nil {
		return err
	}
	if err := request.TargetCredentials.valid("target"); err != nil {
		return err
	}
	return nil
}

func validatedRemoteURL(raw, label string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("%s remote URL is required", label)
	}
	if strings.ContainsAny(value, "\x00\t\r\n ") || strings.HasPrefix(value, "-") {
		return "", fmt.Errorf("%s remote URL contains unsafe characters", label)
	}
	if isSCPRemote(value) {
		at := strings.LastIndex(value, "@")
		if at >= 0 && strings.Contains(value[:at], ":") {
			return "", fmt.Errorf("%s remote URL must not contain embedded credentials", label)
		}
		return value, nil
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("%s remote URL is invalid", label)
	}
	if parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return "", fmt.Errorf("%s remote URL must not contain embedded credentials", label)
		}
		if strings.ToLower(parsed.Scheme) != "ssh" {
			return "", fmt.Errorf("%s remote URL must not contain embedded credentials", label)
		}
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s remote URL must not contain a query or fragment", label)
	}
	if parsed.Scheme != "" && parsed.Host == "" && parsed.Scheme != "file" {
		return "", fmt.Errorf("%s remote URL is missing a host", label)
	}
	if parsed.Scheme == "" && strings.Contains(value, "@") {
		at := strings.LastIndex(value, "@")
		if strings.Contains(value[:at], ":") {
			return "", fmt.Errorf("%s remote URL must not contain embedded credentials", label)
		}
	}
	return value, nil
}

// ValidateRemoteURL rejects unsafe remote forms before they can reach a
// persisted Git remote or a command argument.
func ValidateRemoteURL(raw, label string) (string, error) {
	return validatedRemoteURL(raw, label)
}

func isSCPRemote(value string) bool {
	if strings.Contains(value, "://") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "./") || strings.HasPrefix(value, "../") {
		return false
	}
	colon := strings.IndexByte(value, ':')
	if colon <= 0 || strings.ContainsAny(value[:colon], "/\\") {
		return false
	}
	return strings.Contains(value[:colon], "@")
}

func (e *Engine) mirrorPath(repository provider.Repository) string {
	identity := repository.ID
	if identity == "" {
		identity = repository.FullName
	}
	if identity == "" {
		identity = repository.Name
	}
	hash := sha256.Sum256([]byte(identity))
	return filepath.Join(e.cacheDir, hex.EncodeToString(hash[:]))
}

func (e *Engine) mirrorLock(path string) *sync.Mutex {
	e.lockMu.Lock()
	defer e.lockMu.Unlock()
	if lock, exists := e.locks[path]; exists {
		return lock
	}
	lock := &sync.Mutex{}
	e.locks[path] = lock
	return lock
}

func repositoryName(repository provider.Repository) string {
	if strings.TrimSpace(repository.FullName) != "" {
		return strings.TrimSpace(repository.FullName)
	}
	if strings.TrimSpace(repository.Name) != "" {
		return strings.TrimSpace(repository.Name)
	}
	return strings.TrimSpace(repository.ID)
}

func gitDirArgs(mirrorPath string, args ...string) []string {
	command := make([]string, 0, len(args)+2)
	command = append(command, "--git-dir", mirrorPath)
	return append(command, args...)
}

const (
	askPassModeEnv     = "REPOLICA_ASKPASS_MODE"
	askPassUsernameEnv = "REPOLICA_ASKPASS_USERNAME"
	askPassPasswordEnv = "REPOLICA_ASKPASS_PASSWORD"
)

var (
	selfAskPassMu         sync.RWMutex
	selfAskPassExecutable string
)

// EnableSelfAskPass configures Git credential helpers to re-exec the current
// repolica binary instead of writing temporary scripts under os.TempDir().
// This allows Repolica to run inside containers with --read-only and noexec
// /tmp mounts without losing credential isolation.
func EnableSelfAskPass() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for Git askpass: %w", err)
	}
	selfAskPassMu.Lock()
	selfAskPassExecutable = executable
	selfAskPassMu.Unlock()
	return nil
}

// MaybeRunAskPass handles Git GIT_ASKPASS invocations when repolica is
// re-executed in askpass mode. It returns true when it answered a prompt.
func MaybeRunAskPass(args []string, stdout io.Writer) bool {
	if os.Getenv(askPassModeEnv) != "1" {
		return false
	}
	prompt := ""
	if len(args) > 0 {
		prompt = args[0]
	}
	if strings.Contains(strings.ToLower(prompt), "username") {
		_, _ = fmt.Fprintln(stdout, os.Getenv(askPassUsernameEnv))
	} else {
		_, _ = fmt.Fprintln(stdout, os.Getenv(askPassPasswordEnv))
	}
	return true
}

type askPass struct {
	directory string
	path      string
	selfExec  bool
}

func newAskPass(credentials Credentials) (*askPass, error) {
	if credentials.empty() {
		return &askPass{}, nil
	}
	selfAskPassMu.RLock()
	executable := selfAskPassExecutable
	selfAskPassMu.RUnlock()
	if executable != "" {
		return &askPass{path: executable, selfExec: true}, nil
	}
	directory, err := os.MkdirTemp("", "repolica-askpass-")
	if err != nil {
		return nil, fmt.Errorf("create temporary Git credential helper: %w", err)
	}
	path := filepath.Join(directory, "askpass")
	contents := unixAskPass
	if runtime.GOOS == "windows" {
		path += ".cmd"
		contents = windowsAskPass
	}
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		_ = os.RemoveAll(directory)
		return nil, fmt.Errorf("write temporary Git credential helper: %w", err)
	}
	return &askPass{directory: directory, path: path}, nil
}

func (a *askPass) Close() {
	if a == nil || a.directory == "" {
		return
	}
	_ = os.RemoveAll(a.directory)
}

func (a *askPass) environment(credentials Credentials) map[string]string {
	environment := map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	if a == nil || a.path == "" {
		return environment
	}
	environment["GIT_ASKPASS"] = a.path
	if a.selfExec {
		environment[askPassModeEnv] = "1"
	}
	environment[askPassUsernameEnv] = credentials.Username
	environment[askPassPasswordEnv] = credentials.Password
	return environment
}

func mergedEnvironment(overrides map[string]string) []string {
	if len(overrides) == 0 {
		return nil
	}
	overrideKeys := make(map[string]struct{}, len(overrides))
	for key := range overrides {
		overrideKeys[key] = struct{}{}
	}
	environment := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, overridden := overrideKeys[key]; !overridden {
			environment = append(environment, entry)
		}
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		environment = append(environment, key+"="+overrides[key])
	}
	return environment
}

func redactAndLimit(message string, sensitive []string) string {
	message = strings.TrimSpace(message)
	for _, value := range sensitive {
		if value != "" {
			message = strings.ReplaceAll(message, value, "[REDACTED]")
		}
	}
	if message == "" {
		message = "Git command failed without output"
	}
	if len(message) > maxOutputSize {
		message = message[:maxOutputSize] + "..."
	}
	return message
}

const unixAskPass = `#!/bin/sh
case "$1" in
  *[Uu]sername*) printf '%s\n' "$REPOLICA_ASKPASS_USERNAME" ;;
  *) printf '%s\n' "$REPOLICA_ASKPASS_PASSWORD" ;;
esac
`

const windowsAskPass = `@echo off
echo %1 | findstr /I "Username" >nul
if %errorlevel%==0 (
  echo %REPOLICA_ASKPASS_USERNAME%
) else (
  echo %REPOLICA_ASKPASS_PASSWORD%
)
`
