package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestServerAuthRejectsBadToken verifies that the auth middleware rejects a missing
// or invalid bearer token with 401 (never 200) and accepts a valid one.
func TestServerAuthRejectsBadToken(t *testing.T) {
	s := newStore(t, newClock())
	ag := NewAgents(t.TempDir() + "/agents.json")
	tok, err := ag.Add("alice")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&Server{Store: s, Agents: ag}).Handler())
	defer srv.Close()

	get := func(authHeader string) int {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/whoami", nil)
		if err != nil {
			t.Fatal(err)
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := get(""); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("missing Authorization: status = %d, want 401/403", code)
	}
	if code := get("Bearer not-a-real-token"); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("invalid token: status = %d, want 401/403", code)
	}
	if code := get("Basic " + tok); code != http.StatusUnauthorized {
		t.Fatalf("wrong scheme: status = %d, want 401", code)
	}
	if code := get("Bearer " + tok); code != http.StatusOK {
		t.Fatalf("valid token: status = %d, want 200", code)
	}
	// Sanity: body must not be empty on the valid path (guards against a fake pass).
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/whoami", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "alice") {
		t.Fatalf("whoami body = %q, want it to name the agent", body)
	}
}
