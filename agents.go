package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/sevensevensix776/agentmail/internal/gokit/atomicfile"
)

// Agents maps agent name -> sha256(token), kept in agents.json (0600). The file is
// re-read when its mtime changes, so `admin add-agent` works while the server runs.
type Agents struct {
	path string
	mu   sync.Mutex
	m    map[string]string
	mod  time.Time
}

func NewAgents(path string) *Agents { return &Agents{path: path, m: map[string]string{}} }

func (a *Agents) load() {
	st, err := os.Stat(a.path)
	if err != nil {
		return
	}
	if st.ModTime().Equal(a.mod) {
		return
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		return
	}
	m := map[string]string{}
	if json.Unmarshal(data, &m) == nil {
		a.m, a.mod = m, st.ModTime()
	}
}

// Auth returns the agent name for a bearer token.
func (a *Agents) Auth(token string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.load()
	h := sha(token)
	for name, want := range a.m {
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 {
			return name, true
		}
	}
	return "", false
}

func (a *Agents) Has(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.load()
	_, ok := a.m[name]
	return ok
}

// Add creates or replaces an agent and returns its new token (shown once).
func (a *Agents) Add(name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("agent name %q: use 1-32 chars of a-z 0-9 _ - (and not \"all\")", name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.load()
	token := randHex(24)
	a.m[name] = sha(token)
	data, _ := json.MarshalIndent(a.m, "", "  ")
	if err := ensureDir(a.path); err != nil {
		return "", err
	}
	if err := atomicfile.Write(a.path, data, 0o600); err != nil {
		return "", err
	}
	if st, err := os.Stat(a.path); err == nil {
		a.mod = st.ModTime()
	}
	return token, nil
}
