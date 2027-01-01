package main

import (
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestClientMessageReturnsNotFoundForUnknownID verifies that asking the real
// server for a message ID that does not exist surfaces an ErrNotFound error
// through the real client (not a fake or a stub).
func TestClientMessageReturnsNotFoundForUnknownID(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(filepath.Join(t.TempDir(), "agents.json"))
	tok, err := ag.Add("claude")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()

	c := NewClient(srv.URL, tok)
	if _, err := c.Message("does-not-exist-12345"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Message(unknown id) must return ErrNotFound, got %v", err)
	}
}
