// Package status defines replication health states and their CLI
// representations.
package status

import (
	"encoding/json"
	"fmt"
	"io"
)

// State is the observable health classification for one repository/target
// pair.
type State string

const (
	StateHealthy  State = "healthy"
	StateBehind   State = "behind"
	StateDiverged State = "diverged"
	StateError    State = "error"
)

// RepositoryStatus is intentionally a compact, stable machine-readable
// result. Ref counts keep terminal and JSON output useful without exposing
// provider URLs or credentials.
type RepositoryStatus struct {
	Repository string `json:"repository"`
	Target     string `json:"target"`
	State      State  `json:"state"`
	SourceRefs int    `json:"source_refs"`
	TargetRefs int    `json:"target_refs"`
	Error      string `json:"error,omitempty"`
}

// Report is the complete result of one status operation. Results preserve the
// input order so JSON output remains deterministic.
type Report struct {
	Results []RepositoryStatus `json:"results"`
	Summary Summary            `json:"summary"`
}

// Summary contains aggregate counts for terminal output and automation.
type Summary struct {
	Total    int `json:"total"`
	Healthy  int `json:"healthy"`
	Behind   int `json:"behind"`
	Diverged int `json:"diverged"`
	Error    int `json:"error"`
}

// NewReport creates a report with a non-nil result slice.
func NewReport(results []RepositoryStatus) Report {
	if results == nil {
		results = make([]RepositoryStatus, 0)
	}
	report := Report{Results: results}
	report.Summary = summarize(results)
	return report
}

// HasProblems reports whether any repository is not healthy.
func (r Report) HasProblems() bool {
	return r.Summary.Behind > 0 || r.Summary.Diverged > 0 || r.Summary.Error > 0
}

// WriteJSON writes stable machine-readable output.
func WriteJSON(writer io.Writer, report Report) error {
	if report.Results == nil {
		report = NewReport(nil)
	}
	report.Summary = summarize(report.Results)
	encoder := json.NewEncoder(writer)
	return encoder.Encode(report)
}

// WriteHuman writes concise terminal output.
func WriteHuman(writer io.Writer, report Report) error {
	report.Summary = summarize(report.Results)
	if _, err := fmt.Fprintln(writer, "Repolica status"); err != nil {
		return err
	}
	for _, result := range report.Results {
		marker := "OK "
		switch result.State {
		case StateBehind:
			marker = "WARN"
		case StateDiverged, StateError:
			marker = "ERR"
		}
		if _, err := fmt.Fprintf(writer, "%-4s %-24s %-24s %s (%d/%d refs)", marker, result.Target, result.Repository, result.State, result.TargetRefs, result.SourceRefs); err != nil {
			return err
		}
		if result.Error != "" {
			if _, err := fmt.Fprintf(writer, ": %s", result.Error); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(writer); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(writer, "%d repositories: %d healthy, %d behind, %d diverged, %d error\n", report.Summary.Total, report.Summary.Healthy, report.Summary.Behind, report.Summary.Diverged, report.Summary.Error)
	return err
}

func summarize(results []RepositoryStatus) Summary {
	summary := Summary{Total: len(results)}
	for _, result := range results {
		switch result.State {
		case StateHealthy:
			summary.Healthy++
		case StateBehind:
			summary.Behind++
		case StateDiverged:
			summary.Diverged++
		case StateError:
			summary.Error++
		}
	}
	return summary
}
