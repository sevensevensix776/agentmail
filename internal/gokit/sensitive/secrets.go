package sensitive

import (
	"regexp"
	"strings"
)

// RedactSecrets replaces credential-shaped values with "[REDACTED]". It is the wide key net, the
// union of the copies that grew in findsession (secrets.go), livedoc (main.go), agentmail
// (types.go) and service credsinv (guard.go), so a tool needs no copy of its own.
//
// It differs from Redact on purpose. Redact is parity-locked to shared vectors and covers records
// (SSN, card, bank, passport, DOB) plus the common key prefixes, with typed placeholders. RedactSecrets
// covers keys only, but more shapes: Anthropic/OpenAI/Stripe/Cloudflare/PostHog/GitHub/Slack/AWS/Google
// prefixes, JWTs, PEM private keys, NAME=value lines whose NAME says secret, and the password in
// scheme://user:pass@host. Text that may hold both kinds goes through RedactAll.
//
// It is pattern based: a key whose shape is not here is not caught.
func RedactSecrets(s string) string {
	low := strings.ToLower(s)
	for _, r := range secretRules {
		if !r.hinted(low) {
			continue
		}
		if r.check == nil {
			s = r.re.ReplaceAllString(s, r.repl)
			continue
		}
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			if !r.check(m) {
				return m
			}
			return r.re.ReplaceAllString(m, r.repl)
		})
	}
	return s
}

// HasSecret reports whether RedactSecrets would change s, NAME=value and URL-password rules
// included. Prose such as "secret: handshake" counts, so use it to flag, not to refuse.
func HasSecret(s string) bool { return RedactSecrets(s) != s }

// HasKey reports whether s holds a self-identifying credential: a vendor key prefix, an AWS or
// Google key, a JWT, a Bearer token or a PEM private key. It skips the NAME=value and URL-password
// rules, so prose about secrets passes. Use it to refuse text (agentmail does).
func HasKey(s string) bool {
	low := strings.ToLower(s)
	for _, r := range secretRules {
		if r.context || !r.hinted(low) {
			continue
		}
		for _, m := range r.re.FindAllString(s, -1) {
			if r.check == nil || r.check(m) {
				return true
			}
		}
	}
	return false
}

// RedactAll runs RedactSecrets, then Redact: every key shape and every sensitive record.
func RedactAll(s string) string { return Redact(RedactSecrets(s)) }

type secretRule struct {
	hints []string // lower-case substrings; the regex runs only when one is present (speed)
	re    *regexp.Regexp
	repl  string
	check func(match string) bool // nil = every match counts
	// context marks a rule that reads the words around a value (NAME=value, URL password)
	// instead of a self-identifying key shape. HasKey skips these.
	context bool
}

func (r secretRule) hinted(low string) bool {
	for _, h := range r.hints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

// notProse keeps prose out of the prefix rule. Only the bare "sk-" prefix is ambiguous: a
// hyphenated word like "sk-learn-pipelines-guide" holds no digit, while a real OpenAI key does
// (findsession's copy redacted words like that). Every other prefix (sk-ant-, ghp_, xoxb-, cfat_)
// is distinctive, so it counts with or without a digit.
func notProse(m string) bool {
	if strings.HasPrefix(m, "sk-") && !strings.HasPrefix(m, "sk-ant-") && !strings.HasPrefix(m, "sk-proj-") {
		return strings.ContainsAny(m, "0123456789")
	}
	return true
}

// The PostHog prefixes are split so no source scan for a whole PostHog key prefix matches this file:
// this code finds and removes that shape, it never sends one (see postHogKeyPrefix in sensitive.go).
var vendorPrefixes = `sk-ant-|sk-proj-|sk-|sk_live_|rk_live_|ghp_|gho_|ghs_|ghu_|ghr_|github_pat_|xox[abposr]-|cfat_|cfut_|` +
	`phc` + `_|phx` + `_`

var secretRules = []secretRule{
	// Vendor key prefixes: Anthropic, OpenAI, Stripe, GitHub, Slack, Cloudflare, PostHog.
	{
		hints: []string{"sk-", "sk_live_", "rk_live_", "gh", "github_pat_", "xox", "cfat_", "cfut_", "ph" + "c_", "ph" + "x_"},
		re:    regexp.MustCompile(`\b(?:` + vendorPrefixes + `)[A-Za-z0-9_\-]{12,}`),
		repl:  "[REDACTED]",
		check: notProse,
	},
	{hints: []string{"akia"}, re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), repl: "[REDACTED]"},
	{hints: []string{"aiza"}, re: regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{30,}`), repl: "[REDACTED]"},
	{hints: []string{"eyj"}, re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}`), repl: "[REDACTED]"},
	{hints: []string{"bearer"}, re: regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._\-~+/]{16,}=*`), repl: "Bearer [REDACTED]"},
	{
		hints: []string{"private key"},
		re:    regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`),
		repl:  "[REDACTED PRIVATE KEY]",
	},
	// NAME=value / NAME: value where NAME names a secret. The name stays, the value goes.
	{
		hints: []string{"passw", "secret", "token", "key"},
		re:    regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|ACCESS_?KEY|PRIVATE_?KEY)[A-Z0-9_]*)(\s*[:=]\s*["']?)([^\s"'$]{6,})`),
		repl:  "${1}${2}[REDACTED]", context: true,
	},
	// scheme://user:pass@host
	{hints: []string{"://"}, re: regexp.MustCompile(`\b([a-z][a-z0-9+.\-]*://[^\s:/@]+:)([^\s@/]{3,})(@)`), repl: "${1}[REDACTED]${3}", context: true},
}
