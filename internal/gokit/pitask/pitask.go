// Package pitask owns the header of a task body for pi-worker (repo:, base:, check:, then the prompt). pi-worker
// runs it; agentmail refuses at send time what would not parse (2026-12-17: 3 tasks failed in 0.0s and nothing told
// the sender for 45 minutes).
// Test: go test ./pitask.
package pitask

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TaskSpec describes a single work item.
type TaskSpec struct {
	Repo   string
	Base   string
	Check  string
	Prompt string
}

// ParseTaskBody parses the leading header lines (repo:, base:, check:) of a body
// and treats everything after the header block as the prompt.
func ParseTaskBody(body string) (TaskSpec, error) {
	var spec TaskSpec
	lines := strings.Split(body, "\n")
	end := 0

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		low := strings.ToLower(trimmed)
		assigned := false
		switch {
		case strings.HasPrefix(low, "repo:"):
			spec.Repo = strings.TrimSpace(trimmed[len("repo:"):])
			assigned = true
		case strings.HasPrefix(low, "base:"):
			spec.Base = strings.TrimSpace(trimmed[len("base:"):])
			assigned = true
		case strings.HasPrefix(low, "check:"):
			spec.Check = strings.TrimSpace(trimmed[len("check:"):])
			assigned = true
		}
		if !assigned {
			break
		}
		end = i + 1
	}

	spec.Prompt = strings.TrimSpace(strings.Join(lines[end:], "\n"))

	if strings.HasPrefix(spec.Repo, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return TaskSpec{}, err
		}
		spec.Repo = filepath.Join(home, strings.TrimPrefix(spec.Repo, "~/"))
	}

	if spec.Base == "" {
		spec.Base = "HEAD"
	}

	if spec.Repo == "" {
		return TaskSpec{}, fmt.Errorf("repo is required")
	}
	if !filepath.IsAbs(spec.Repo) {
		return TaskSpec{}, fmt.Errorf("repo must be an absolute path")
	}
	if spec.Prompt == "" {
		return TaskSpec{}, fmt.Errorf("prompt is required")
	}

	return spec, nil
}

// Loud keeps the output of a check that pipes into "grep -q", so a failure says why. The exit code stays the same.
func Loud(check string) string {
	return strings.ReplaceAll(check, "| grep -q", "| tee /dev/stderr | grep -q")
}
