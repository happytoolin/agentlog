// Package redact replaces secrets (API keys, tokens, private keys) in stored text with
// a marker such as [REDACTED:github] before anything is written to the store.
//
// Three sets of rules can be combined: "secrets" (the default: key formats with a fixed
// shape), "gitleaks" (the rules of the gitleaks scanner) and "pii" (personal data). Rule
// files in the gitleaks format and plain patterns add to them.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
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
	// From says how many bytes before the end of a hint a match can start. With it, the
	// pattern is only tried there and not on the whole text: short hints occur by chance all
	// over base64 images, which are most of the bytes of some transcripts.
	From []int

	// The rest is for rules of the gitleaks and pii sets.

	// inStrings rules run on every string of a JSON line, decoded, and not on the line itself.
	inStrings bool
	// deep rules run on the line and also on its strings, decoded, because their patterns
	// do not expect the escapes of JSON.
	deep bool
	// group is the capture group to replace; 0 is the whole match, -1 the first that is set.
	group int
	// find gives the places to look at instead of Hints.
	find func(string) []int
	// check says whether a match is a real one.
	check func(match, secret string) bool
}

// wordStart matches the start of text, a character that cannot be part of a token, or a
// JSON escape (\n, \t ...). "-" counts as part of one: base64url data (encrypted reasoning,
// signatures) is long enough to contain "-hf_" or "-sk-" by chance.
const wordStart = `(^|[^A-Za-z0-9_-]|\\[nrtbf])`

// Builtin are the rules applied by default. Each needs a fixed prefix or structure, so
// ordinary text and code rarely match.
var Builtin = []Rule{
	{Name: "private-key", Pattern: `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`, Hints: []string{"PRIVATE KEY-----"}},
	{Name: "anthropic", Pattern: `sk-ant-[A-Za-z0-9_-]{20,}`, Word: true, Hints: []string{"sk-ant-"}, From: []int{7}},
	// Project, service and admin keys, or a legacy key: letters and digits only, so
	// kebab-case names such as sk-learn-... do not match.
	{Name: "openai", Pattern: `sk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{40,}|[A-Za-z0-9]{32,}\b)`, Word: true, Hints: []string{"sk-"}, From: []int{3}},
	{Name: "github", Pattern: `(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{60,})`, Word: true, Hints: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}, From: []int{4, 11}},
	{Name: "aws", Pattern: `(?:AKIA|ASIA)[0-9A-Z]{16}\b`, Word: true, Hints: []string{"AKIA", "ASIA"}, From: []int{4}},
	// The case-insensitive s and k also match ſ and the Kelvin sign, which are longer, so the
	// hints have neither.
	{Name: "aws-secret", Pattern: `((?i:aws_secret_access_key|secret_access_key|secretaccesskey)\\?["']?\s*[:=]\s*\\?["']?)[A-Za-z0-9/+]{40}\b`, Keep: true,
		Hints: []string{"ecret_acce", "ecretacce"}, From: []int{11, 10, 12}},
	// Exactly 39 characters: "AIza" also occurs by chance in longer base64 data.
	{Name: "google", Pattern: `AIza[0-9A-Za-z_-]{34}(?:[0-9A-Za-z_]\b|-\B)`, Word: true, Hints: []string{"AIza"}, From: []int{4}},
	{Name: "slack", Pattern: `xox[abposr]-[0-9][A-Za-z0-9-]{9,}`, Word: true, Hints: []string{"xox"}, From: []int{3}},
	{Name: "stripe", Pattern: `[rs]k_live_[A-Za-z0-9]{20,}`, Word: true, Hints: []string{"k_live_"}, From: []int{8}},
	{Name: "npm", Pattern: `npm_[A-Za-z0-9]{36}\b`, Word: true, Hints: []string{"npm_"}, From: []int{4}},
	{Name: "huggingface", Pattern: `hf_[A-Za-z0-9]{34,}`, Word: true, Hints: []string{"hf_"}, From: []int{3}},
	{Name: "jwt", Pattern: `eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`, Word: true, Hints: []string{"eyJ"}, From: []int{3}},
	{Name: "bearer", Pattern: `((?i:authorization)\\?["']?\s*[:=]\s*\\?["']?(?i:bearer)\s+)[A-Za-z0-9._~+/=-]{20,}`, Keep: true,
		Hints: []string{"uthorization", "UTHORIZATION"}, From: []int{13}},
}

type compiled struct {
	Rule
	core string // the pattern without the word-start group: matches a superset
	re   func() *regexp.Regexp
	// reach is the length of the longest match, or 0 to search the whole text.
	reach int
	// at is the pattern anchored to the start of the text, for rules with From.
	at *regexp.Regexp
}

// Options choose the rules.
type Options struct {
	Off      bool
	Presets  []string // of Presets; nil means just "secrets"
	Files    []string // rule files in the gitleaks format
	Patterns []string // extra RE2 patterns
	Skip     []string // names of rules to leave out
	Allow    []string // RE2 patterns; a match that contains one is kept
}

// Presets are the names of the built-in sets of rules.
var Presets = []string{"secrets", "gitleaks", "pii"}

type ruleset struct {
	rules   []compiled
	allow   []*regexp.Regexp
	words   *words // finds the hints of all rules in one pass
	anyRow  bool   // a rule has no pattern that DuckDB can look for
	inside  bool   // a rule looks inside the strings of JSON
	off     bool
	version string
}

var active *ruleset

func init() {
	if err := Configure(Options{}); err != nil {
		panic(err)
	}
}

// Configure sets the rules.
func Configure(o Options) error {
	if o.Presets == nil {
		o.Presets = []string{"secrets"}
	}
	var rules []Rule
	h := sha256.New()
	for _, p := range o.Presets {
		switch p {
		case "secrets":
			rules = append(rules, Builtin...)
		case "gitleaks":
			rs, err := defaultGitleaks()
			if err != nil {
				return err
			}
			for _, r := range rs {
				if !slices.Contains(noisy, r.Name) {
					rules = append(rules, r)
				}
			}
		case "pii":
			rules = append(rules, personal...)
		default:
			return fmt.Errorf("redact preset %q: use %s", p, strings.Join(Presets, ", "))
		}
	}
	for _, f := range o.Files {
		rs, sum, err := gitleaksFile(f)
		if err != nil {
			return fmt.Errorf("redact rules %s: %w", f, err)
		}
		rules = append(rules, rs...)
		fmt.Fprintf(h, "file %x\x00", sum)
	}
	for i, p := range o.Patterns {
		rules = append(rules, Rule{Name: fmt.Sprintf("custom-%d", i+1), Pattern: p})
	}
	for _, n := range o.Skip {
		if !slices.ContainsFunc(rules, func(r Rule) bool { return r.Name == n }) {
			return fmt.Errorf("redact skip %q: no such rule is active", n)
		}
	}
	set := &ruleset{off: o.Off}
	for _, p := range o.Allow {
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("redact allow %q: %w", p, err)
		}
		set.allow = append(set.allow, re)
		fmt.Fprintf(h, "allow %s\x00", p)
	}
	seen := map[string]bool{}
	var hints [][]string
	for _, r := range rules {
		if slices.Contains(o.Skip, r.Name) || seen[r.Name+"\x00"+r.Pattern] {
			continue
		}
		seen[r.Name+"\x00"+r.Pattern] = true
		c := compiled{Rule: r, core: r.Pattern}
		if r.Word {
			c.Pattern, c.Keep = wordStart+"(?:"+r.Pattern+")", true
		}
		if r.deep {
			// Hundreds of long patterns: compile each when a text first needs it.
			c.re = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(c.Pattern) })
			set.anyRow = true
		} else {
			re, err := regexp.Compile(c.Pattern)
			if err != nil {
				return fmt.Errorf("redact pattern %q: %w", c.Pattern, err)
			}
			if c.Keep && re.NumSubexp() < 1 {
				return fmt.Errorf("redact rule %s keeps group 1 but has no group", c.Name)
			}
			c.re = func() *regexp.Regexp { return re }
			if len(r.From) > 0 {
				c.at = regexp.MustCompile("^(?:" + r.Pattern + ")")
			}
		}
		if r.deep && len(r.Hints) > 0 || r.inStrings {
			c.reach = maxLen(c.Pattern)
		}
		set.inside = set.inside || r.deep || r.inStrings
		set.rules = append(set.rules, c)
		hints = append(hints, r.Hints)
		fmt.Fprintf(h, "%s\x00%s\x00%v\x00", c.Name, c.Pattern, c.Keep)
	}
	set.words = newWords(hints)
	set.version = hex.EncodeToString(h.Sum(nil))[:16]
	if o.Off {
		set.version = "off"
	}
	active = set
	return nil
}

// Marker is what a secret of the named kind is replaced with.
func Marker(name string) string { return "[REDACTED:" + name + "]" }

// String returns s with every secret replaced.
func String(s string) string { return active.apply(s, nil) }

// Kinds returns the names of the rules that change s.
func Kinds(s string) []string {
	var out []string
	active.apply(s, func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	})
	return out
}

func (a *ruleset) apply(s string, found func(string)) string {
	if a.off || s == "" {
		return s
	}
	isJSON := a.inside && (s[0] == '{' || s[0] == '[') && gjson.Valid(s)
	s = a.pass(s, found, func(c *compiled) bool { return !c.inStrings || !isJSON }, isJSON)
	if isJSON {
		s = eachString(s, func(v string, escaped bool) string { return a.inner(v, escaped, found, 0) })
	}
	return s
}

// inner redacts one decoded string of a JSON line. A string can hold JSON itself, such as
// the output of a tool, so it goes a few levels down.
func (a *ruleset) inner(v string, escaped bool, found func(string), depth int) string {
	// Without escapes the pass over the whole line has seen the string as it is.
	v = a.pass(v, found, func(c *compiled) bool { return c.inStrings || (c.deep && escaped) }, false)
	if depth < 3 && escaped && len(v) > 1 && (v[0] == '{' || v[0] == '[') && gjson.Valid(v) {
		v = eachString(v, func(w string, esc bool) string { return a.inner(w, esc, found, depth+1) })
	}
	return v
}

// pass applies the rules that use selects. With keepJSON set, a deep rule that would break
// the JSON is left out; it runs on the strings later.
func (a *ruleset) pass(s string, found func(string), use func(*compiled) bool, keepJSON bool) string {
	hit := a.words.in(s)
	for i := range a.rules {
		c := &a.rules[i]
		at := hit[i]
		if len(c.Hints) > 0 && at == nil || !use(c) {
			continue
		}
		if c.find != nil {
			if at = c.find(s); at == nil {
				continue
			}
		}
		out := a.replace(c, s, at, found)
		if out == s || keepJSON && c.deep && !gjson.Valid(out) {
			continue
		}
		s, hit = out, a.words.in(out)
	}
	return s
}

func (a *ruleset) replace(c *compiled, s string, at []int, found func(string)) string {
	var b strings.Builder
	last := 0
	for _, m := range c.matches(s, at) {
		from, to := m[0], m[1]
		switch {
		case c.Keep:
			from = m[3]
		case c.group > 0 && 2*c.group+1 < len(m) && m[2*c.group] >= 0:
			from, to = m[2*c.group], m[2*c.group+1]
		case c.group < 0:
			for g := 2; g < len(m); g += 2 {
				if m[g] >= 0 && m[g+1] > m[g] {
					from, to = m[g], m[g+1]
					break
				}
			}
		}
		if c.deep || c.inStrings {
			// Do not cut an escape such as \n or \" in half.
			if from > 0 && slashes(s[:from])%2 == 1 {
				from++
			}
			if to > from && slashes(s[from:to])%2 == 1 {
				to--
			}
		}
		if from >= to || from < last {
			continue
		}
		secret := s[from:to]
		if c.check != nil && (strings.Contains(secret, "[REDACTED:") || !c.check(s[m[0]:m[1]], secret)) {
			continue
		}
		if slices.ContainsFunc(a.allow, func(re *regexp.Regexp) bool { return re.MatchString(secret) }) {
			continue
		}
		b.WriteString(s[last:from])
		b.WriteString(Marker(c.Name))
		last = to
		if found != nil {
			found(c.Name)
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// slashes counts the backslashes at the end of s.
func slashes(s string) int {
	n := 0
	for n < len(s) && s[len(s)-1-n] == '\\' {
		n++
	}
	return n
}

// Candidate returns a cheap DuckDB condition that is true for every value of col that
// holds a secret, and for few others: one regular expression over the union of the rules.
// With gitleaks rules it is always true, because their keywords ("key", "token") occur in
// most rows anyway.
func Candidate(col string) string {
	if active.off {
		return "false"
	}
	if active.anyRow {
		return "true"
	}
	core := []string{"$^"}
	for _, c := range active.rules {
		core = append(core, "(?:"+c.core+")")
	}
	return fmt.Sprintf("regexp_matches(%s, %s)", col, quote(strings.Join(core, "|")))
}

// Names lists the active rules in the order they are applied.
func Names() []string {
	var out []string
	for _, c := range active.rules {
		out = append(out, c.Name)
	}
	return out
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Fingerprint identifies the active rules. When it changes, stored data written under
// the old rules is rewritten.
func Fingerprint() string { return active.version }

// Disabled reports whether redaction is off.
func Disabled() bool { return active.off }
