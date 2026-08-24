// Package replication coordinates provider discovery, target provisioning,
// and the provider-neutral Git mirror engine for one synchronization run.
package replication

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/hamakyo/repolica/internal/mirror"
	"github.com/hamakyo/repolica/internal/provider"
	"github.com/hamakyo/repolica/internal/status"
	"github.com/hamakyo/repolica/internal/verify"
)

// Syncer is the provider-neutral mirror operation used by Service. The
// interface keeps planning and orchestration testable without a live Git
// transport.
type Syncer interface {
	Sync(context.Context, []mirror.SyncRequest) (mirror.SyncReport, error)
}

// Verifier is the optional post-sync observable ref verification boundary.
type Verifier interface {
	VerifyAll(context.Context, []verify.Request) status.Report
}

// Target combines a provider adapter with the runtime credentials used by Git
// transport. Credentials are held in memory only for the duration of a run.
type Target struct {
	Name        string
	Adapter     provider.Target
	Credentials mirror.Credentials
}

// ServiceConfig describes one source and its configured targets.
type ServiceConfig struct {
	Source            provider.Source
	SourceCredentials mirror.Credentials
	Targets           []Target
	Syncer            Syncer
	Verify            bool
	Verifier          Verifier
}

// Service executes one complete synchronization run. A Service is safe to
// reuse for scheduled runs; the mirror engine owns per-repository cache locks.
type Service struct {
	source            provider.Source
	sourceCredentials mirror.Credentials
	targets           []Target
	syncer            Syncer
	verify            bool
	verifier          Verifier
}

// NewService validates and creates a reusable synchronization service.
func NewService(config ServiceConfig) (*Service, error) {
	if config.Source == nil {
		return nil, fmt.Errorf("replication source is required")
	}
	if config.Syncer == nil {
		return nil, fmt.Errorf("replication syncer is required")
	}
	if config.Verify && config.Verifier == nil {
		return nil, fmt.Errorf("replication verifier is required when verification is enabled")
	}
	if len(config.Targets) == 0 {
		return nil, fmt.Errorf("replication requires at least one target")
	}
	targets := make([]Target, len(config.Targets))
	copy(targets, config.Targets)
	for index, target := range targets {
		if target.Adapter == nil {
			return nil, fmt.Errorf("replication target %d adapter is required", index)
		}
		if strings.TrimSpace(target.Name) == "" {
			return nil, fmt.Errorf("replication target %d name is required", index)
		}
		if err := validateCredentials(target.Credentials, fmt.Sprintf("target %q", target.Name)); err != nil {
			return nil, err
		}
	}
	if err := validateCredentials(config.SourceCredentials, "source"); err != nil {
		return nil, err
	}
	return &Service{
		source:            config.Source,
		sourceCredentials: config.SourceCredentials,
		targets:           targets,
		syncer:            config.Syncer,
		verify:            config.Verify,
		verifier:          config.Verifier,
	}, nil
}

// Result records one repository/target outcome.
type Result struct {
	Repository string
	Target     string
	MirrorPath string
	Phase      string
	Err        error
}

// Report contains all outcomes from one synchronization run, including
// provisioning failures that never reached Git transport.
type Report struct {
	Results []Result
}

// Failed returns the per-target failures in the report.
func (r Report) Failed() []Result {
	failed := make([]Result, 0)
	for _, result := range r.Results {
		if result.Err != nil {
			failed = append(failed, result)
		}
	}
	return failed
}

// AggregateError summarizes failures while preserving the complete report.
func (r Report) AggregateError() error {
	failed := r.Failed()
	if len(failed) == 0 {
		return nil
	}
	return &BatchError{Failures: failed}
}

// BatchError is returned when one or more repository/target pairs fail.
type BatchError struct {
	Failures []Result
}

func (e *BatchError) Error() string {
	if len(e.Failures) == 0 {
		return "replication failed"
	}
	message := fmt.Sprintf("%d repository/target synchronization(s) failed", len(e.Failures))
	for _, failure := range e.Failures {
		message += fmt.Sprintf("\n- %s -> %s (%s): %v", failure.Repository, failure.Target, failure.Phase, failure.Err)
	}
	return message
}

// RunOnce discovers repositories, ensures each target project, and mirrors
// every provisioned target. A failure for one pair does not prevent unrelated
// pairs from being attempted.
func (s *Service) RunOnce(ctx context.Context) (Report, error) {
	if ctx == nil {
		return Report{}, fmt.Errorf("replication run requires a non-nil context")
	}
	repositories, err := s.source.Discover(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("discover source repositories: %w", err)
	}

	type plannedRequest struct {
		repository string
		target     string
	}
	requests := make([]mirror.SyncRequest, 0, len(repositories)*len(s.targets))
	verificationRequests := make([]verify.Request, 0, cap(requests))
	planned := make([]plannedRequest, 0, cap(requests))
	report := Report{Results: make([]Result, 0, len(repositories)*len(s.targets))}
	for _, target := range s.targets {
		for _, repository := range repositories {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			targetRepository, err := target.Adapter.EnsureRepository(ctx, repository)
			if err != nil {
				report.Results = append(report.Results, Result{
					Repository: repositoryName(repository),
					Target:     target.Name,
					Phase:      "provision",
					Err:        err,
				})
				continue
			}
			requests = append(requests, mirror.SyncRequest{
				Repository:        repository,
				Target:            targetRepository,
				SourceCredentials: s.sourceCredentials,
				TargetCredentials: target.Credentials,
			})
			verificationRequests = append(verificationRequests, verify.Request{
				Repository:        repository,
				Target:            targetRepository,
				TargetName:        target.Name,
				SourceCredentials: s.sourceCredentials,
				TargetCredentials: target.Credentials,
			})
			planned = append(planned, plannedRequest{
				repository: repositoryName(repository),
				target:     target.Name,
			})
		}
	}

	if len(requests) > 0 {
		syncReport, syncErr := s.syncer.Sync(ctx, requests)
		syncResultPositions := make([]int, len(planned))
		for index, plan := range planned {
			syncResultPositions[index] = len(report.Results)
			if index >= len(syncReport.Results) {
				report.Results = append(report.Results, Result{
					Repository: plan.repository,
					Target:     plan.target,
					Phase:      "sync",
					Err:        fmt.Errorf("syncer returned no result"),
				})
				continue
			}
			syncResult := syncReport.Results[index]
			report.Results = append(report.Results, Result{
				Repository: plan.repository,
				Target:     plan.target,
				MirrorPath: syncResult.MirrorPath,
				Phase:      syncResult.Phase,
				Err:        syncResult.Err,
			})
		}
		if len(syncReport.Results) > len(planned) {
			return report, fmt.Errorf("syncer returned %d results for %d requests", len(syncReport.Results), len(planned))
		}
		if s.verify {
			verificationReport := s.verifier.VerifyAll(ctx, verificationRequests)
			for index, plan := range planned {
				if index >= len(verificationReport.Results) {
					report.Results = append(report.Results, Result{
						Repository: plan.repository,
						Target:     plan.target,
						Phase:      "verify",
						Err:        fmt.Errorf("verifier returned no result"),
					})
					continue
				}
				if index >= len(syncReport.Results) || syncReport.Results[index].Err != nil {
					continue
				}
				verificationResult := verificationReport.Results[index]
				if verificationResult.State == status.StateHealthy {
					continue
				}
				result := &report.Results[syncResultPositions[index]]
				if result.Err == nil {
					result.Phase = "verify"
					result.Err = verificationError(verificationResult)
				}
			}
			if len(verificationReport.Results) > len(planned) {
				return report, fmt.Errorf("verifier returned %d results for %d requests", len(verificationReport.Results), len(planned))
			}
		}
		if syncErr != nil && report.AggregateError() == nil {
			return report, syncErr
		}
	}
	return report, report.AggregateError()
}

func verificationError(result status.RepositoryStatus) error {
	if strings.TrimSpace(result.Error) != "" {
		return fmt.Errorf("verification state %q: %s", result.State, result.Error)
	}
	return fmt.Errorf("verification state %q", result.State)
}

// WriteHuman writes a concise one-run summary suitable for terminal and
// daemon logs. It intentionally omits mirror paths because they can contain
// host-specific filesystem details.
func WriteHuman(writer io.Writer, report Report) error {
	if _, err := fmt.Fprintln(writer, "Repolica sync"); err != nil {
		return err
	}
	completed := 0
	for _, result := range report.Results {
		marker := "OK  "
		if result.Err != nil {
			marker = "ERR "
		} else {
			completed++
		}
		if _, err := fmt.Fprintf(writer, "%-4s %-24s %-24s %s", marker, result.Target, result.Repository, result.Phase); err != nil {
			return err
		}
		if result.Err != nil {
			if _, err := fmt.Fprintf(writer, ": %s", result.Err); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(writer); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(writer, "%d repository/target pairs: %d complete, %d failed\n", len(report.Results), completed, len(report.Results)-completed)
	return err
}

func validateCredentials(credentials mirror.Credentials, label string) error {
	if credentials.Username == "" && credentials.Password == "" {
		return nil
	}
	if credentials.Username == "" || credentials.Password == "" {
		return fmt.Errorf("%s credentials require both username and password", label)
	}
	return nil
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
