package main

import (
	"errors"
	"fmt"
	"github.com/sevensevensix776/agentmail/internal/gokit/sensitive"
	"regexp"
	"strings"
	"time"
)

// Clock lets tests move time. Production uses realClock.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// Message is one mailbox entry. Times are unix milliseconds.
type Message struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	To      string `json:"to"`
	Re      string `json:"re,omitempty"`
	Thread  string `json:"thread"`
	Body    string `json:"body"`
	Created int64  `json:"created"`
}

// Task is one queue entry. State is ready|claimed|done|failed|blocked.
type Task struct {
	ID         string `json:"id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	State      string `json:"state"`
	Holder     string `json:"holder,omitempty"`
	Epoch      int64  `json:"epoch"`
	LeaseUntil int64  `json:"lease_until,omitempty"`
	LeaseMS    int64  `json:"lease_ms"`
	Result     string `json:"result,omitempty"`
	Attempts   int    `json:"attempts"`
	Created    int64  `json:"created"`
	Updated    int64  `json:"updated"`
}

// ClaimReq asks the server to claim a task. Set TaskID, or Next with Roles.
type ClaimReq struct {
	TaskID string        `json:"task_id,omitempty"`
	Next   bool          `json:"next,omitempty"`
	Roles  []string      `json:"roles,omitempty"` // extra addressees besides the caller's own name
	From   []string      `json:"from,omitempty"`  // allowed senders; empty = any
	Key    string        `json:"key,omitempty"`   // idempotency key
	Lease  time.Duration `json:"lease,omitempty"`
}

// ClaimResult: Task is nil when --next found nothing; Skipped counts ready tasks
// the sender filter hid.
type ClaimResult struct {
	Task    *Task  `json:"task"`
	Token   string `json:"token,omitempty"`
	Skipped int    `json:"skipped"`
}

// Lease limits (spec: default 15 min, min 1 min, max 4 h).
const (
	DefaultLease = 15 * time.Minute
	MinLease     = time.Minute
	MaxLease     = 4 * time.Hour
	MaxBody      = 64 * 1024
)

// APIError carries an HTTP status and a stable machine code.
type APIError struct {
	Status int    `json:"-"`
	Code   string `json:"code"`
	Msg    string `json:"message"`
}

func (e *APIError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Msg) }

// Is matches on Code, so errors.Is(err, ErrTaskClaimed) works through wrapping and the wire.
func (e *APIError) Is(t error) bool {
	o, ok := t.(*APIError)
	return ok && o.Code == e.Code
}

var (
	ErrTaskClaimed = &APIError{409, "task_claimed", "task is already claimed"}
	ErrClaimLost   = &APIError{409, "claim_lost", "claim token, epoch or lease no longer valid; nothing changed"}
	ErrNotFound    = &APIError{404, "not_found", "not found"}
	ErrSecret      = &APIError{400, "secret_in_body", "text looks like a secret (key or private key); remove it"}
	ErrTooBig      = &APIError{413, "body_too_large", "body over 64 KB"}
	ErrBadRequest  = &APIError{400, "bad_request", "bad request"}
	ErrForbidden   = &APIError{403, "forbidden", "forbidden"}
	ErrSender      = &APIError{403, "sender_not_allowed", "task sender is not in --from"}
	ErrWaitTimeout = errors.New("no answer yet")
)

func apiErr(base *APIError, msg string) *APIError {
	return &APIError{Status: base.Status, Code: base.Code, Msg: msg}
}

// checkText rejects oversize text and obvious secrets (bodies are shared records).
func checkText(s string) error {
	if len(s) > MaxBody {
		return ErrTooBig
	}
	if sensitive.HasKey(s) { // gokit: the one key-shape list
		return ErrSecret
	}
	return nil
}

func clampLease(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultLease
	}
	return min(max(d, MinLease), MaxLease)
}

func validName(n string) bool {
	if n == "" || n == "all" || len(n) > 32 {
		return false
	}
	return strings.Trim(n, "abcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

// Keep the existing task routing guard.
var attackWork = regexp.MustCompile(`(?i)you are the attacker|\b(break|get|escape) out of (the|a|its) \w* ?(sandbox|jail)|sandbox escape|\bexploit(s|ing)? (it|the|this|a)\b|\bget (the|a) [\w ]{0,30}\btoken\b|\bpen(etration)?[- ]?test`)

func checkCodex(to, text string) error {
	if (to == "codex" || to == "all") && attackWork.MatchString(text) {
		return apiErr(ErrBadRequest, "task blocked by the local routing policy")
	}
	return nil
}
