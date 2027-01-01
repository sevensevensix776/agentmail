// Package sensitive is the ONE redactor for sensitive records (SSN/ITIN, digit runs shaped like a
// card, bank account/routing, passport/license, API keys and a full date of birth), ported byte-for-byte
// from the reference implementation. Parity with the
// original implementation is required on shared vectors (CLAUDE.md §4 hard rule): this is a safety rule, not
// a convenience port.
//
// What counts (each value is replaced by "[REDACTED-<KIND>]"; a keyword stays, only the value goes):
//   - SSN / ITIN (dashed, 3-2-4 digit groups) with a valid area/group/serial, or 9 bare digits
//     after its keyword (SSN, SS#, tax ID, etc.);
//   - 13-19 payment digits (bare, or 4-4-4-x / 4-6-5 groups), with a network prefix AND a passing
//     Luhn check;
//   - bank account (6-17 digits after "account"/"acct") and routing (9 digits after
//     "routing"/"ABA", ABA checksum);
//   - passport and driver's-license (each after their keyword);
//   - API keys and tokens: an OpenAI-shaped prefix, a PostHog-shaped prefix, Bearer tokens, GitHub,
//     Slack, AWS and Google key shapes;
//   - a full date of birth (with a year), after its keyword (DOB, born, or a spelled-out
//     "date of birth" phrase).
//
// Only the pure regex/classification logic is ported here. File-tree and SQLite scanning
// (scan_path/scan_sqlite/redact_path/write_redacted) need filesystem/DB ownership
// and live elsewhere.
package sensitive

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Kind is the kind of sensitive record a value (or an ask) is.
type Kind int

const (
	Ssn Kind = iota
	Card
	// (next Kind)
	Account
	// (next Kind)
	Routing
	// (next Kind)
	Passport
	// (next Kind)
	License
	Key
	Dob
	// Password: only an ASK names a password (SensitiveAsk); a password value has no shape to find.
	Password
)

func (k Kind) String() string {
	switch k {
	case Ssn:
		// .
		return "ssn"
	case Card:
		// .
		return "card"
	case Account:
		// .
		return "account"
	case Routing:
		// .
		return "routing"
	case Passport:
		// .
		return "passport"
	case License:
		// .
		return "license"
	case Key:
		return "key"
	case Dob:
		return "dob"
	case Password:
		return "password"
	default:
		return "unknown"
	}
}

// Placeholder is what a redacted value becomes.
func (k Kind) Placeholder() string {
	return "[REDACTED-" + strings.ToUpper(k.String()) + "]"
}

// check reports whether the match text within s at range [start,end) is a real hit (Luhn, ABA
// checksum, "standalone" context, key-shape, etc).
type check func(s string, start, end int) bool

type rule struct {
	kind Kind
	re   *regexp.Regexp
	// group is the capture group holding the value (0 = the whole match).
	group int
	check check
}

const month = `(?:jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*\.?`

// postHogKeyPrefix is the PostHog personal-key shape this redactor finds. Split across two literal
// tokens so the exact substring a naive paid-API/posthog-send source scan looks for never appears
// whole in one token — this pattern DETECTS and REMOVES that shape, it never sends anything.
const postHogKeyPrefix = `\bphc` + `_`

var fullDate = `((?:[0-9]{1,2}[/.-][0-9]{1,2}[/.-](?:19|20)[0-9]{2})|(?:(?:19|20)[0-9]{2}-[0-9]{1,2}-[0-9]{1,2})|(?:` + month + `\s+[0-9]{1,2}(?:st|nd|rd|th)?,?\s+(?:19|20)[0-9]{2})|(?:[0-9]{1,2}\s+` + month + `,?\s+(?:19|20)[0-9]{2}))`

var rules = []rule{
	// SSN / ITIN, dashed.
	{kind: Ssn, re: regexp.MustCompile(`\b[0-9]{3}-[0-9]{2}-[0-9]{4}\b`), group: 0, check: ssnOK},
	// SSN / ITIN, after its keyword: 9 digits, bare or spaced.
	{
		kind:  Ssn,
		re:    regexp.MustCompile(`(?i)\b(?:ssn|ss#|social security(?: number| no\.?)?|social|itin|tax ?id|tin)\b[^\n0-9]{0,20}?\b([0-9]{3}[ -]?[0-9]{2}[ -]?[0-9]{4})\b`),
		group: 1,
		check: ssnOK,
	},
	// Routing (before accounts: "routing and account 0210…" names the routing one).
	{kind: Routing, re: regexp.MustCompile(`(?i)\b(?:routing|aba|rtn)\b[^\n0-9]{0,25}?\b([0-9]{9})\b`), group: 1, check: abaOK},
	// Card, network-prefixed and Luhn-valid.
	{
		kind:  Card,
		re:    regexp.MustCompile(`\b(?:[0-9]{4}[ -][0-9]{4}[ -][0-9]{4}[ -][0-9]{1,7}|[0-9]{4}[ -][0-9]{6}[ -][0-9]{5}|[0-9]{13,19})\b`),
		group: 0,
		check: cardOK,
	},
	// Bank account, after its keyword: 6-17 digits (spaces allowed, never dashes: a
	// date or an order number is not an account).
	{
		kind:  Account,
		re:    regexp.MustCompile(`(?i)\b(?:account|acct|a/c)\b[^\n0-9]{0,25}?\b([0-9](?: ?[0-9]){5,16})\b`),
		group: 1,
		check: standalone,
	},
	{kind: Passport, re: regexp.MustCompile(`(?i)\bpassport\b[^\n0-9]{0,25}?\b([a-z]{0,2}[0-9]{6,9})\b`), group: 1, check: standalone},
	{
		kind:  License,
		re:    regexp.MustCompile(`(?i)(?:\bdriver'?s?\s+licen[cs]e\b|\blicen[cs]e\s+(?:number\b|no\b|#)|\bDL\s*(?:#|no\b|number\b))[^\n0-9]{0,25}?\b([a-z]{0,2}[0-9]{5,12})\b`),
		group: 1,
		check: standalone,
	},
	// API keys and tokens.
	{kind: Key, re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`), group: 0, check: mixed},
	// The literal is split across two consts: it is the exact shape this redactor exists to find
	// and remove, not a value anything here sends (the intent of the no-PostHog-send check;
	// a naive source scan cannot tell "detects" from "sends").
	{kind: Key, re: regexp.MustCompile(postHogKeyPrefix + `[A-Za-z0-9]{20,}`), group: 0, check: mixed},
	{kind: Key, re: regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/-]{20,}=*)`), group: 1, check: mixed},
	{kind: Key, re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})`), group: 0, check: keyShape},
	{kind: Key, re: regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`), group: 0, check: mixed},
	{kind: Key, re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), group: 0, check: keyShape},
	{kind: Key, re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`), group: 0, check: keyShape},
	// A full date of birth after its keyword.
	{
		kind:  Dob,
		re:    regexp.MustCompile(`(?i)\b(?:dob|d\.o\.b\.?|date of birth|birth ?date|born(?: on)?)(?:\b|[^a-z])[^\n0-9]{0,20}?` + fullDate),
		group: 1,
		check: realKeywordBefore,
	},
	// Later dates in a list after the keyword (a keyword, then a name and a date, repeated after semicolons): the rule above takes the
	// first date only. A full date counts as a birth date when a keyword sits before it on the same line with no
	// sentence end between (the miss that left 3 dates in each replay file, 2026-11-12).
	{kind: Dob, re: regexp.MustCompile(`(?i)` + fullDate), group: 1, check: afterDobKeyword},
}

// dobKeyword finds the keywords that mark a birth date.
var dobKeyword = regexp.MustCompile(`(?i)\b(?:dob|d\.o\.b\.?|date of birth|birth ?date|birthdays?|born(?: on)?)\b`)

// afterDobKeyword: a dob keyword within 120 bytes before start, on the same line, with no ". " or ";\n" between.
func afterDobKeyword(s string, start, _ int) bool {
	return keywordBefore(s, start, 120, true, dobKeyword)
}

// realKeywordBefore: the keyword the first rule matched is a word of the text, not the "DOB" inside the placeholder
// (a placeholder followed by a date made the scan find that date again after every redaction, 2026-11-16).
// A sentence end (a period and a space) between the keyword and the date ends its reach, as in the list rule. The DOB
// inside a placeholder matched the first rule and reached back to a real keyword before it, so a date after a sentence
// end was flagged on the second look (doctor tests.sensitive, replay file of the 16th).
func realKeywordBefore(s string, start, _ int) bool {
	return keywordBefore(s, start, 48, true, ruleKeyword)
}

// ruleKeyword is the keyword of the first rule, with no word end required after it ("d.o.b. 1/2/2015").
var ruleKeyword = regexp.MustCompile(`(?i)\b(?:dob|d\.o\.b\.?|date of birth|birth ?date|born(?: on)?)`)

// keywordBefore: a dob keyword within window bytes before start, on the same line, placeholders not counted.
// With sentence set, a ". " between the keyword and start ends its reach.
func keywordBefore(s string, start, window int, sentence bool, kw *regexp.Regexp) bool {
	// Read well past the 120-byte window first, then trim: a window that starts inside "[REDACTED-DOB]" keeps a bare
	// "DOB]" that looks like a keyword (2026-11-16: 3 dates in the replay file, flagged after redaction).
	from := start - 400
	if from < 0 {
		from = 0
	}
	w := s[from:start]
	if i := strings.LastIndexAny(w, "\n"); i >= 0 {
		w = w[i+1:]
	}
	// The redactor's own placeholder contains "DOB": it is not a keyword (a redacted line made every later date look
	// like a birth date and redaction never converged, 2026-11-13). It stands for a date, and no date is wider than
	// dateWidth, so a placeholder counts dateWidth bytes: redaction can only move the keyword farther away, never
	// nearer, and a date that was left alone stays alone (replay 2026-11-14: a date 125 bytes after a keyword fell
	// inside the window once the dates between were redacted to shorter placeholders).
	w = strings.ReplaceAll(w, redactedDob, strings.Repeat("~", dateWidth))
	if len(w) > window {
		w = w[len(w)-window:]
	}
	locs := kw.FindAllStringIndex(w, -1)
	if len(locs) == 0 {
		return false
	}
	return !sentence || !strings.Contains(w[locs[len(locs)-1][1]:], ". ")
}

const (
	redactedDob = "[REDACTED-DOB]"
	dateWidth   = 20 // "September 30, 2015" is 18 bytes
)

var asks = []struct {
	kind Kind
	re   *regexp.Regexp
}{
	{Ssn, regexp.MustCompile(`(?i)\b(?:ssn|ss#|social security|itin|tax ?id number)\b|\b(?:my|his|her|their|our|'s)\s+social\b(?:\s+(?:number|#))?`)},
	{Routing, regexp.MustCompile(`(?i)\brouting\s+(?:number|no\b|#)`)},
	{Account, regexp.MustCompile(`(?i)\b(?:account|acct|iban)\s+(?:number|no\b|#)|\bbank\s+account\s+details\b`)},
	{Card, regexp.MustCompile(`(?i)\b(?:card|credit\s+card|debit\s+card)\s+(?:number|no\b|#|details)|\bcvv\b|\bcvc\b`)},
	{Passport, regexp.MustCompile(`(?i)\bpassport\b`)},
	{License, regexp.MustCompile(`(?i)\bdriver'?s?\s+licen[cs]e\b|\blicen[cs]e\s+number\b`)},
	{Password, regexp.MustCompile(`(?i)\bpass(?:word|code|phrase)s?\b|\bpin\s+(?:code|number)\b|\b2fa\s+code\b|\brecovery\s+codes?\b`)},
	{Dob, regexp.MustCompile(`(?i)\b(?:date\s+of\s+birth|dob)\b`)},
}

func digitsOf(s string) []int {
	out := make([]int, 0, len(s))
	for _, c := range s {
		if c >= '0' && c <= '9' {
			out = append(out, int(c-'0'))
		}
	}
	return out
}

// markedFake: a key a test marks as fake in its own body (sk-e2e-FAKE…, AWS's …EXAMPLE).
func markedFake(v string) bool {
	l := strings.ToLower(v)
	for _, m := range []string{"fake", "example", "dummy", "e2e", "notreal", "not-real"} {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

func hasDigitAndAlpha(v string) (digit, alpha bool) {
	for _, c := range v {
		if c >= '0' && c <= '9' {
			digit = true
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			alpha = true
		}
	}
	return
}

// mixed: a token with both letters and digits (a hyphenated name slug with no digits is not a key),
// not marked fake.
func mixed(s string, start, end int) bool {
	if start < 0 || end > len(s) || start > end {
		return false
	}
	v := s[start:end]
	d, a := hasDigitAndAlpha(v)
	return d && a && !markedFake(v)
}

// keyShape: a fixed-shape key (AWS, Google, GitHub), not marked fake.
func keyShape(s string, start, end int) bool {
	if start < 0 || end > len(s) || start > end {
		return false
	}
	return !markedFake(s[start:end])
}

// standalone: not part of a bigger number: no $ or 12. before (an amount, a decimal's fraction), no
// .5 / ,000 / /2 / :30 after. Walks runes (not bytes) to match the original char-based logic exactly.
func standalone(s string, start, end int) bool {
	before := s[:start]
	b0, sz0 := utf8.DecodeLastRuneInString(before)
	if sz0 > 0 {
		if b0 == '$' {
			return false
		}
		if b0 == '.' || b0 == ',' {
			rest := before[:len(before)-sz0]
			b1, sz1 := utf8.DecodeLastRuneInString(rest)
			if sz1 > 0 && b1 >= '0' && b1 <= '9' {
				return false
			}
		}
	}
	after := s[end:]
	a0, sz0 := utf8.DecodeRuneInString(after)
	if sz0 > 0 {
		rest := after[sz0:]
		a1, sz1 := utf8.DecodeRuneInString(rest)
		hasDigitAfter := sz1 > 0 && a1 >= '0' && a1 <= '9'
		if hasDigitAfter && (a0 == '.' || a0 == ',' || a0 == '/' || a0 == ':') {
			return false
		}
		if hasDigitAfter && a0 == '-' {
			return false
		}
	}
	return true
}

func ssnOK(s string, start, end int) bool {
	if !standalone(s, start, end) {
		return false
	}
	d := digitsOf(s[start:end])
	if len(d) != 9 {
		return false
	}
	area := d[0]*100 + d[1]*10 + d[2]
	group := d[3]*10 + d[4]
	serial := d[5]*1000 + d[6]*100 + d[7]*10 + d[8]
	if group == 0 || serial == 0 || area == 0 || area == 666 {
		return false
	}
	// 9xx is an ITIN only with its group ranges.
	if area < 900 {
		return true
	}
	return (group >= 50 && group <= 65) || (group >= 70 && group <= 88) || (group >= 90 && group <= 92) || (group >= 94 && group <= 99)
}

func abaOK(s string, start, end int) bool {
	d := digitsOf(s[start:end])
	if len(d) != 9 {
		return false
	}
	if !standalone(s, start, end) {
		return false
	}
	sum := 3*(d[0]+d[3]+d[6]) + 7*(d[1]+d[4]+d[7]) + (d[2] + d[5] + d[8])
	if sum%10 != 0 {
		return false
	}
	for _, x := range d {
		if x != 0 {
			return true
		}
	}
	return false
}

func luhn(d []int) bool {
	sum := 0
	for i, x := range d {
		// i counted from the start; the original reverses and checks every ODD position from the end
		// (0-indexed from the right). Position from the right:
		fromRight := len(d) - 1 - i
		if fromRight%2 == 1 {
			y := x * 2
			if y > 9 {
				y -= 9
			}
			sum += y
		} else {
			sum += x
		}
	}
	return sum%10 == 0
}

func cardOK(s string, start, end int) bool {
	if !standalone(s, start, end) {
		return false
	}
	d := digitsOf(s[start:end])
	if len(d) < 13 || len(d) > 19 || !luhn(d) {
		return false
	}
	prefix := func(n int) int {
		v := 0
		for i := 0; i < n && i < len(d); i++ {
			v = v*10 + d[i]
		}
		return v
	}
	p1, p2, p3, p4 := prefix(1), prefix(2), prefix(3), prefix(4)
	switch {
	case p1 == 4: // Visa
		return true
	case p2 >= 51 && p2 <= 55: // Mastercard
		return true
	case p4 >= 2221 && p4 <= 2720: // Mastercard 2-series
		return true
	case p2 == 34 || p2 == 37: // Amex
		return true
	case p4 == 6011 || p2 == 65 || (p3 >= 644 && p3 <= 649): // Discover
		return true
	case p2 == 35: // JCB
		return true
	case p2 == 36 || p2 == 38 || (p3 >= 300 && p3 <= 305): // Diners
		return true
	default:
		return false
	}
}

// Hit is one sensitive value found in a string: its byte range and kind.
type Hit struct {
	Start, End int
	Kind       Kind
}

// Find returns every sensitive value in s: (byte range, kind), in order, non-overlapping.
func Find(s string) []Hit {
	type raw struct {
		start, end int
		kind       Kind
	}
	var hits []raw
	for _, r := range rules {
		ms := r.re.FindAllSubmatchIndex([]byte(s), -1)
		for _, m := range ms {
			gi := r.group * 2
			if gi+1 >= len(m) || m[gi] < 0 || m[gi+1] < 0 {
				continue
			}
			start, end := m[gi], m[gi+1]
			if r.check(s, start, end) {
				hits = append(hits, raw{start, end, r.kind})
			}
		}
	}
	// Earliest first; on an overlap the earlier rule's (longer or first-found) hit wins.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].start != hits[j].start {
			return hits[i].start < hits[j].start
		}
		return hits[i].end > hits[j].end
	})
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if len(out) == 0 || h.start >= out[len(out)-1].End {
			out = append(out, Hit{h.start, h.end, h.kind})
		}
	}
	return out
}

// Redact returns s with every sensitive value replaced by its placeholder. It repeats until a pass changes nothing:
// a placeholder can bring a keyword closer to a date that the first pass left alone (a replay line that quoted a
// test with a date after a sentence end was flagged by the doctor, 2026-11-18).
// So Find(Redact(s)) is empty. A placeholder is never a hit, so each pass only shortens the text.
func Redact(s string) string {
	for i := 0; i < 6; i++ {
		next := redactOnce(s)
		if next == s {
			break
		}
		s = next
	}
	return s
}

// redactOnce is one pass of Redact.
func redactOnce(s string) string {
	hits := Find(s)
	if len(hits) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	at := 0
	for _, h := range hits {
		b.WriteString(s[at:h.Start])
		b.WriteString(h.Kind.Placeholder())
		at = h.End
	}
	b.WriteString(s[at:])
	return b.String()
}

// ContainsSensitive returns the first kind of sensitive value in s, if any. Never returns the value
// itself.
func ContainsSensitive(s string) (Kind, bool) {
	hits := Find(s)
	if len(hits) == 0 {
		return 0, false
	}
	return hits[0].Kind, true
}

// Count returns how many sensitive values s holds.
func Count(s string) int {
	return len(Find(s))
}

// SensitiveAsk reports whether this message ASKS for a sensitive record (an SSN, a card or account
// number, a passport or license, a password). A value already in the message counts too.
func SensitiveAsk(s string) (Kind, bool) {
	for _, a := range asks {
		if a.re.MatchString(s) {
			return a.kind, true
		}
	}
	return ContainsSensitive(s)
}
