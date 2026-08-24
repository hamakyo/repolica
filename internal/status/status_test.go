package status

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWriteHumanReportsEveryStateAndSummary(t *testing.T) {
	report := NewReport([]RepositoryStatus{
		{Repository: "octocat/healthy", Target: "home", State: StateHealthy, SourceRefs: 2, TargetRefs: 2},
		{Repository: "octocat/behind", Target: "home", State: StateBehind, SourceRefs: 2, TargetRefs: 1, Error: "target project is missing"},
		{Repository: "octocat/diverged", Target: "home", State: StateDiverged, SourceRefs: 2, TargetRefs: 2},
		{Repository: "octocat/error", Target: "home", State: StateError, Error: "permission denied"},
	})

	var output bytes.Buffer
	if err := WriteHuman(&output, report); err != nil {
		t.Fatalf("WriteHuman() error = %v", err)
	}
	for _, want := range []string{
		"Repolica status",
		"healthy",
		"behind",
		"diverged",
		"permission denied",
		"4 repositories: 1 healthy, 1 behind, 1 diverged, 1 error",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("human output does not contain %q: %s", want, output.String())
		}
	}
	if !report.HasProblems() {
		t.Fatal("HasProblems() = false, want true")
	}
}

func TestWriteJSONHasStableMachineReadableShape(t *testing.T) {
	report := NewReport([]RepositoryStatus{
		{Repository: "octocat/repo", Target: "home", State: StateHealthy, SourceRefs: 1, TargetRefs: 1},
	})
	var output bytes.Buffer
	if err := WriteJSON(&output, report); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	var decoded struct {
		Results []RepositoryStatus `json:"results"`
		Summary Summary            `json:"summary"`
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v; output = %s", err, output.String())
	}
	if len(decoded.Results) != 1 || decoded.Results[0].State != StateHealthy {
		t.Fatalf("JSON results = %#v, want one healthy result", decoded.Results)
	}
	if decoded.Summary.Total != 1 || decoded.Summary.Healthy != 1 {
		t.Fatalf("JSON summary = %#v, want total=1 healthy=1", decoded.Summary)
	}
}
