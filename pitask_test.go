package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPiTaskBodyRejected(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "mail.db"), realClock{})
	if err != nil {
		t.Fatal(err)
	}
	queued := func() int {
		tasks, err := s.Tasks("claude", TaskFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	bad := "Repo: some-repo (your isolated clone)\n\nfix the page"
	for _, to := range []string{"pi", "pi-second", "pi-docs"} {
		if _, err := s.CreateTask("claude", to, "t", bad, 0); err == nil || !strings.Contains(err.Error(), "repo must be an absolute path") {
			t.Fatalf("%s: %v", to, err)
		}
	}
	if n := queued(); n != 0 {
		t.Fatalf("%d queued after a refusal", n)
	}
	if _, err := s.CreateTask("claude", "pi", "t", "repo: /tmp/r\n\nfix the page", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask("claude", "opencode", "t", bad, 0); err != nil {
		t.Fatalf("another role's body is not pi-worker's: %v", err)
	}
	if n := queued(); n != 2 {
		t.Fatalf("%d queued, want 2", n)
	}
}
