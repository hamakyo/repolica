// Package verify enumerates source and target Git refs and classifies their
// observable replication state.
package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/status"
)

const (
	sourceVerifyRefspec = "+refs/*:refs/repolica-source/*"
	targetVerifyRefspec = "+refs/*:refs/repolica-target/*"
)

// RefSet maps a branch or tag ref name to its object ID.
type RefSet map[string]string

// Request describes the source and target endpoints to verify. TargetMissing
// is used by orchestration code when the target project does not exist yet;
// that condition is a degraded/behind state rather than a transport error.
type Request struct {
	Repository        provider.Repository
	Target            provider.TargetRepository
	TargetName        string
	SourceCredentials mirror.Credentials
	TargetCredentials mirror.Credentials
	TargetMissing     bool
	TargetError       error
}

// Result includes the compact status plus the ref sets used to derive it.
type Result struct {
	Status     status.RepositoryStatus
	SourceRefs RefSet
	TargetRefs RefSet
}

// VerifierConfig controls Git command execution and verification concurrency.
type VerifierConfig struct {
	Runner      mirror.CommandRunner
	Concurrency int
}

// Verifier compares source and target refs through the injectable Git runner.
type Verifier struct {
	runner      mirror.CommandRunner
	concurrency int
}

// NewVerifier creates a verifier with a bounded worker count.
func NewVerifier(config VerifierConfig) (*Verifier, error) {
	if config.Concurrency < 1 {
		return nil, fmt.Errorf("verification concurrency must be at least 1, got %d", config.Concurrency)
	}
	runner := config.Runner
	if runner == nil {
		runner = mirror.ExecRunner{}
	}
	return &Verifier{runner: runner, concurrency: config.Concurrency}, nil
}

// Verify enumerates both remotes and returns a status even when one operation
// fails. This keeps one repository's transport/API failure isolated from the
// rest of a status run.
func (v *Verifier) Verify(ctx context.Context, request Request) Result {
	result := Result{Status: status.RepositoryStatus{
		Repository: repositoryName(request.Repository),
		Target:     targetName(request),
		State:      status.StateError,
	}}
	if ctx == nil {
		result.Status.Error = "verification requires a non-nil context"
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Status.Error = err.Error()
		return result
	}

	sourceURL, err := mirror.ValidateRemoteURL(request.Repository.FetchURL, "source")
	if err != nil {
		result.Status.Error = err.Error()
		return result
	}
	sourceRefs, err := v.listRefs(ctx, "source ref enumeration", sourceURL, request.SourceCredentials)
	result.SourceRefs = sourceRefs
	result.Status.SourceRefs = len(sourceRefs)
	if err != nil {
		result.Status.Error = err.Error()
		return result
	}

	if request.TargetMissing {
		result.Status.State = status.StateBehind
		result.Status.Error = "target project is missing"
		return result
	}
	if request.TargetError != nil {
		result.Status.Error = request.TargetError.Error()
		return result
	}
	targetURL, err := mirror.ValidateRemoteURL(request.Target.PushURL, "target")
	if err != nil {
		result.Status.Error = err.Error()
		return result
	}
	targetRefs, err := v.listRefs(ctx, "target ref enumeration", targetURL, request.TargetCredentials)
	result.TargetRefs = targetRefs
	result.Status.TargetRefs = len(targetRefs)
	if err != nil {
		result.Status.Error = err.Error()
		return result
	}

	state, err := v.classify(ctx, request, sourceURL, targetURL, sourceRefs, targetRefs)
	if err != nil {
		result.Status.Error = err.Error()
		return result
	}
	result.Status.State = state
	return result
}

// VerifyAll verifies requests with bounded concurrency and preserves request
// order in the returned report.
func (v *Verifier) VerifyAll(ctx context.Context, requests []Request) status.Report {
	if ctx == nil {
		ctx = context.Background()
	}
	results := make([]status.RepositoryStatus, len(requests))
	if len(requests) == 0 {
		return status.NewReport(results)
	}
	type job struct {
		index   int
		request Request
	}
	jobs := make(chan job)
	workers := v.concurrency
	if workers > len(requests) {
		workers = len(requests)
	}

	var waitGroup sync.WaitGroup
	waitGroup.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer waitGroup.Done()
			for item := range jobs {
				results[item.index] = v.Verify(ctx, item.request).Status
			}
		}()
	}
	for index, request := range requests {
		select {
		case jobs <- job{index: index, request: request}:
		case <-ctx.Done():
			results[index] = status.RepositoryStatus{
				Repository: repositoryName(request.Repository),
				Target:     targetName(request),
				State:      status.StateError,
				Error:      ctx.Err().Error(),
			}
		}
	}
	close(jobs)
	waitGroup.Wait()
	return status.NewReport(results)
}

// ParseRefs parses `git ls-remote --heads --tags --refs` output.
func ParseRefs(output string) (RefSet, error) {
	refs := make(RefSet)
	for lineNumber, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("invalid Git ref output on line %d", lineNumber+1)
		}
		ref := fields[1]
		if !strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/") {
			return nil, fmt.Errorf("unsupported Git ref %q", ref)
		}
		if previous, exists := refs[ref]; exists && previous != fields[0] {
			return nil, fmt.Errorf("Git ref %q appeared with conflicting object IDs", ref)
		}
		refs[ref] = fields[0]
	}
	return refs, nil
}

// CompareRefs classifies only from observed ref tips. Verify uses ancestry
// checks for differing branch tips when it can distinguish behind from
// diverged; this helper remains useful for deterministic callers and tests.
func CompareRefs(source, target RefSet) status.State {
	if refSetsEqual(source, target) {
		return status.StateHealthy
	}
	for ref := range source {
		if _, exists := target[ref]; !exists {
			return status.StateBehind
		}
	}
	for ref := range target {
		if _, exists := source[ref]; !exists {
			return status.StateDiverged
		}
	}
	return status.StateDiverged
}

func (v *Verifier) listRefs(ctx context.Context, operation, remoteURL string, credentials mirror.Credentials) (RefSet, error) {
	runtimeCredentials, err := mirror.NewRuntimeCredentials(credentials)
	if err != nil {
		return nil, err
	}
	defer runtimeCredentials.Close()
	result, err := mirror.RunCommand(ctx, v.runner, operation,
		[]string{"ls-remote", "--heads", "--tags", "--refs", remoteURL},
		runtimeCredentials.Environment(), []string{remoteURL, credentials.Username, credentials.Password})
	if err != nil {
		return nil, err
	}
	return ParseRefs(result.Stdout)
}

func (v *Verifier) classify(ctx context.Context, request Request, sourceURL, targetURL string, source, target RefSet) (status.State, error) {
	if refSetsEqual(source, target) {
		return status.StateHealthy, nil
	}
	missing := false
	extra := false
	differing := make([]refPair, 0)
	for ref, sourceHash := range source {
		targetHash, exists := target[ref]
		if !exists {
			missing = true
			continue
		}
		if sourceHash != targetHash {
			differing = append(differing, refPair{ref: ref, sourceHash: sourceHash, targetHash: targetHash})
		}
	}
	for ref := range target {
		if _, exists := source[ref]; !exists {
			extra = true
		}
	}
	if extra {
		return status.StateDiverged, nil
	}
	if len(differing) == 0 {
		if missing {
			return status.StateBehind, nil
		}
		return status.StateDiverged, nil
	}

	hasBehind := missing
	for _, pair := range differing {
		if !strings.HasPrefix(pair.ref, "refs/heads/") {
			return status.StateDiverged, nil
		}
		behind, err := v.targetIsBehind(ctx, request, sourceURL, targetURL, pair)
		if err != nil {
			return status.StateError, err
		}
		if !behind {
			return status.StateDiverged, nil
		}
		hasBehind = true
	}
	if hasBehind {
		return status.StateBehind, nil
	}
	return status.StateDiverged, nil
}

type refPair struct {
	ref        string
	sourceHash string
	targetHash string
}

func (v *Verifier) targetIsBehind(ctx context.Context, request Request, sourceURL, targetURL string, pair refPair) (bool, error) {
	directory, err := os.MkdirTemp("", "repolica-verify-")
	if err != nil {
		return false, fmt.Errorf("create verification repository: %w", err)
	}
	defer os.RemoveAll(directory)

	if _, err := mirror.RunCommand(ctx, v.runner, "initialize verification repository", []string{"init", "--bare", directory}, nil, nil); err != nil {
		return false, err
	}

	sourceCredentials, err := mirror.NewRuntimeCredentials(request.SourceCredentials)
	if err != nil {
		return false, err
	}
	defer sourceCredentials.Close()
	targetCredentials, err := mirror.NewRuntimeCredentials(request.TargetCredentials)
	if err != nil {
		return false, err
	}
	defer targetCredentials.Close()

	if _, err := mirror.RunCommand(ctx, v.runner, "fetch source objects", []string{
		"--git-dir", directory, "fetch", "--no-tags", sourceURL, sourceVerifyRefspec,
	}, sourceCredentials.Environment(), []string{sourceURL, request.SourceCredentials.Username, request.SourceCredentials.Password}); err != nil {
		return false, err
	}
	if _, err := mirror.RunCommand(ctx, v.runner, "fetch target objects", []string{
		"--git-dir", directory, "fetch", "--no-tags", targetURL, targetVerifyRefspec,
	}, targetCredentials.Environment(), []string{targetURL, request.TargetCredentials.Username, request.TargetCredentials.Password}); err != nil {
		return false, err
	}

	_, err = mirror.RunCommand(ctx, v.runner, "compare branch ancestry", []string{
		"--git-dir", directory, "merge-base", "--is-ancestor", pair.targetHash, pair.sourceHash,
	}, nil, nil)
	if err == nil {
		return true, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func refSetsEqual(source, target RefSet) bool {
	if len(source) != len(target) {
		return false
	}
	for ref, sourceHash := range source {
		if target[ref] != sourceHash {
			return false
		}
	}
	return true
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

func targetName(request Request) string {
	if strings.TrimSpace(request.TargetName) != "" {
		return strings.TrimSpace(request.TargetName)
	}
	return strings.TrimSpace(request.Target.FullName)
}
