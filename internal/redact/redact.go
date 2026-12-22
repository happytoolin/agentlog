// Package redact replaces secrets (API keys, tokens, private keys) in stored text with
// a marker such as [REDACTED:github] before anything is written to the store.
//
// The patterns use RE2 syntax, which both Go's regexp and DuckDB's regexp_replace use,
// so rows written at ingest and rows rewritten in the store by DuckDB come out the same.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Rule is one kind of secret. When Keep is set, capture group 1 is kept (a label such as
// "Authorization: Bearer ") and only the rest of the match is replaced.
type Rule struct {
	Name    string
	Pattern string
	Keep    bool
	// Word requires the match to start a word. It is written as a kept group instead of \b
	// because in raw JSON a key often follows an escape such as \n, where \b fails.
	Word bool
	// Hints are literals one of which every match contains. Text without any of them is
	// skipped without running the pattern. Empty means always run it.
	Hints []string
}

// wordStart matches the start of text, a character that cannot be part of a token, or a
// JSON escape (\n, \t ...). "-" counts as part of one: base64url data (encrypted reasoning,
// signatures) is long enough to contain "-hf_" or "-sk-" by chance.
const wordStart = `(^|[^A-Za-z0-9_-]|\\[nrtbf])`

// Builtin are the rules applied by default. Each needs a fixed prefix or structure, so
// ordinary text and code rarely match.
var Builtin = []Rule{
	{Name: "private-key", Pattern: `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`, Hints: []string{"PRIVATE KEY-----"}},
	{Name: "anthropic", Pattern: `sk-ant-[A-Za-z0-9_-]{20,}`, Word: true, Hints: []string{"sk-ant-"}},
	// Project, service and admin keys, or a legacy key: letters and digits only, so
	// kebab-case names such as sk-learn-... do not match.
	{Name: "openai", Pattern: `sk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{40,}|[A-Za-z0-9]{32,}\b)`, Word: true, Hints: []string{"sk-"}},
	{Name: "github", Pattern: `(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{60,})`, Word: true, Hints: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}},
	{Name: "aws", Pattern: `(?:AKIA|ASIA)[0-9A-Z]{16}\b`, Word: true, Hints: []string{"AKIA", "ASIA"}},
	{Name: "aws-secret", Pattern: `((?i:aws_secret_access_key|secret_access_key|secretaccesskey)\\?["']?\s*[:=]\s*\\?["']?)[A-Za-z0-9/+]{40}\b`, Keep: true,
		Hints: []string{"ecret_access_key", "ECRET_ACCESS_KEY", "ecretAccessKey"}},
	// Exactly 39 characters: "AIza" also occurs by chance in longer base64 data.
	{Name: "google", Pattern: `AIza[0-9A-Za-z_-]{34}(?:[0-9A-Za-z_]\b|-\B)`, Word: true, Hints: []string{"AIza"}},
	{Name: "slack", Pattern: `xox[abposr]-[0-9][A-Za-z0-9-]{9,}`, Word: true, Hints: []string{"xox"}},
	{Name: "stripe", Pattern: `[rs]k_live_[A-Za-z0-9]{20,}`, Word: true, Hints: []string{"k_live_"}},
	{Name: "npm", Pattern: `npm_[A-Za-z0-9]{36}\b`, Word: true, Hints: []string{"npm_"}},
	{Name: "huggingface", Pattern: `hf_[A-Za-z0-9]{34,}`, Word: true, Hints: []string{"hf_"}},
	{Name: "jwt", Pattern: `eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`, Word: true, Hints: []string{"eyJ"}},
	{Name: "bearer", Pattern: `((?i:authorization)\\?["']?\s*[:=]\s*\\?["']?(?i:bearer)\s+)[A-Za-z0-9._~+/=-]{20,}`, Keep: true,
		Hints: []string{"uthorization", "UTHORIZATION"}},
}

type compiled struct {
	Rule
	core string // the pattern without the word-start group: matches a superset
	re   *regexp.Regexp
}

var (
	active []compiled
	hints  []string // every hint of every rule, for the fast "nothing to do" check
	always bool     // a rule without hints exists
	off    bool
)

func init() {
	if err := Configure(false, nil); err != nil {
		panic(err)
	}
}

// Configure sets the rules: the built-in ones plus extra RE2 patterns from the config.
// With disabled set, nothing is redacted.
func Configure(disabled bool, extra []string) error {
	rules := append([]Rule(nil), Builtin...)
	for i, p := range extra {
		rules = append(rules, Rule{Name: fmt.Sprintf("custom-%d", i+1), Pattern: p})
	}
	var cs []compiled
	var hs []string
	alw := false
	for _, r := range rules {
		core := r.Pattern
		if r.Word {
			r.Pattern, r.Keep = wordStart+"(?:"+r.Pattern+")", true
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return fmt.Errorf("redact pattern %q: %w", r.Pattern, err)
		}
		if r.Keep && re.NumSubexp() < 1 {
			return fmt.Errorf("redact rule %s keeps group 1 but has no group", r.Name)
		}
		cs = append(cs, compiled{r, core, re})
		hs = append(hs, r.Hints...)
		if len(r.Hints) == 0 {
			alw = true
		}
	}
	active, hints, always, off = cs, hs, alw, disabled
	return nil
}

// Marker is what a secret of the named kind is replaced with.
func Marker(name string) string { return "[REDACTED:" + name + "]" }

func mayMatch(s string) bool {
	if always {
		return true
	}
	for _, h := range hints {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

// String returns s with every secret replaced.
func String(s string) string {
	if off || s == "" || !mayMatch(s) {
		return s
	}
	for _, c := range active {
		if len(c.Hints) > 0 && !containsAny(s, c.Hints) {
			continue
		}
		rep := Marker(c.Name)
		if c.Keep {
			rep = "${1}" + rep
		}
		s = c.re.ReplaceAllString(s, rep)
	}
	return s
}

func containsAny(s string, hs []string) bool {
	for _, h := range hs {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

// SQL returns a DuckDB expression that redacts the string expression col the same way
// String does. Rows without a possible match are returned unchanged after one scan.
func SQL(col string) string {
	if off {
		return col
	}
	e := col
	for _, c := range active {
		rep := Marker(c.Name)
		if c.Keep {
			rep = `\1` + rep
		}
		e = fmt.Sprintf("regexp_replace(%s, %s, %s, 'g')", e, quote(c.Pattern), quote(rep))
	}
	return fmt.Sprintf("CASE WHEN %s THEN %s ELSE %s END", Candidate(col), e, col)
}

// Candidate returns a cheap DuckDB condition that is true for every value of col that
// holds a secret, and for few others: one regular expression over the union of the rules.
// Scanning a whole store is several times faster this way than with Matches, which tests
// each rule exactly; use Matches on the candidates.
func Candidate(col string) string {
	if off {
		return "false"
	}
	var core []string
	for _, c := range active {
		core = append(core, "(?:"+c.core+")")
	}
	return fmt.Sprintf("regexp_matches(%s, %s)", col, quote(strings.Join(core, "|")))
}

// Matches returns a DuckDB condition that is true when col holds a secret. It tests each
// rule on its own, so filter with Candidate first on large inputs.
func Matches(col string) string {
	if off {
		return "false"
	}
	var conds []string
	for _, c := range active {
		conds = append(conds, condition(col, c))
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

// MatchesKind is Matches for one rule, by name; false for an unknown name.
func MatchesKind(col, name string) string {
	for _, c := range active {
		if c.Name == name && !off {
			return condition(col, c)
		}
	}
	return "false"
}

// condition checks the cheap literal hints before running the pattern.
func condition(col string, c compiled) string {
	re := fmt.Sprintf("regexp_matches(%s, %s)", col, quote(c.Pattern))
	if len(c.Hints) == 0 {
		return re
	}
	var hs []string
	for _, h := range c.Hints {
		hs = append(hs, fmt.Sprintf("contains(%s, %s)", col, quote(h)))
	}
	return "((" + strings.Join(hs, " OR ") + ") AND " + re + ")"
}

// Names lists the active rules in the order they are applied.
func Names() []string {
	var out []string
	for _, c := range active {
		out = append(out, c.Name)
	}
	return out
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Fingerprint identifies the active rules. When it changes, stored data written under
// the old rules is rewritten.
func Fingerprint() string {
	if off {
		return "off"
	}
	h := sha256.New()
	for _, c := range active {
		fmt.Fprintf(h, "%s\x00%s\x00%v\x00", c.Name, c.Pattern, c.Keep)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Disabled reports whether redaction is off.
func Disabled() bool { return off }
