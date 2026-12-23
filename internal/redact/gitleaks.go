package redact

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

//go:embed gitleaks.toml
var gitleaksTOML []byte

// noisy rules of gitleaks are left out of the preset. generic-api-key takes any random
// looking value next to a word such as "key" or "token", and transcripts are full of ids
// and hashes like that. A rule file still gets it with [extend] useDefault = true.
var noisy = []string{"generic-api-key"}

type allowlist struct {
	Condition   string   `toml:"condition"`
	Paths       []string `toml:"paths"`
	Commits     []string `toml:"commits"`
	Regexes     []string `toml:"regexes"`
	RegexTarget string   `toml:"regexTarget"`
	StopWords   []string `toml:"stopwords"`
	TargetRules []string `toml:"targetRules"`
}

type gitleaksConfig struct {
	Extend struct {
		UseDefault    bool     `toml:"useDefault"`
		Path          string   `toml:"path"`
		DisabledRules []string `toml:"disabledRules"`
	} `toml:"extend"`
	Allowlist  *allowlist  `toml:"allowlist"`
	Allowlists []allowlist `toml:"allowlists"`
	Rules      []struct {
		ID          string      `toml:"id"`
		Regex       string      `toml:"regex"`
		Path        string      `toml:"path"`
		SecretGroup int         `toml:"secretGroup"`
		Entropy     float64     `toml:"entropy"`
		Keywords    []string    `toml:"keywords"`
		Allowlist   *allowlist  `toml:"allowlist"`
		Allowlists  []allowlist `toml:"allowlists"`
	} `toml:"rules"`
}

var (
	defaultOnce  sync.Once
	defaultRules []Rule
	defaultErr   error
)

func defaultGitleaks() ([]Rule, error) {
	defaultOnce.Do(func() { defaultRules, defaultErr = parseGitleaks(gitleaksTOML) })
	return defaultRules, defaultErr
}

func gitleaksFile(path string) ([]Rule, [32]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, err
	}
	rules, err := parseGitleaks(b)
	for _, r := range rules {
		if _, e := regexp.Compile(r.Pattern); e != nil && err == nil {
			err = fmt.Errorf("rule %s: %w", r.Name, e)
		}
	}
	return rules, sha256.Sum256(b), err
}

// parseGitleaks reads the rules of a gitleaks configuration. What depends on files and
// commits does not apply to a transcript: rules for certain paths are left out, and so
// are the paths and commits of allowlists.
func parseGitleaks(b []byte) ([]Rule, error) {
	var c gitleaksConfig
	if err := toml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.Extend.Path != "" {
		return nil, fmt.Errorf("[extend] path is not supported: list both files instead")
	}
	global := c.Allowlists
	if c.Allowlist != nil {
		global = append(global, *c.Allowlist)
	}
	var out []Rule
	own := map[string]bool{}
	for _, r := range c.Rules {
		if r.ID == "" {
			return nil, fmt.Errorf("a rule has no id")
		}
		own[r.ID] = true
		if r.Regex == "" || r.Path != "" {
			continue
		}
		lists := r.Allowlists
		if r.Allowlist != nil {
			lists = append(lists, *r.Allowlist)
		}
		for _, g := range global {
			if len(g.TargetRules) == 0 || slices.Contains(g.TargetRules, r.ID) {
				lists = append(lists, g)
			}
		}
		allowed, err := allows(lists)
		if err != nil {
			return nil, fmt.Errorf("rule %s: %w", r.ID, err)
		}
		group := r.SecretGroup
		if group == 0 {
			group = -1
		}
		generic, entropy := strings.HasPrefix(r.ID, "generic"), r.Entropy
		out = append(out, Rule{Name: r.ID, Pattern: r.Regex, Hints: r.Keywords, deep: true, group: group,
			check: func(match, secret string) bool {
				if entropy > 0 && shannon(secret) <= entropy {
					return false
				}
				if generic && !strings.ContainsAny(secret, "0123456789") {
					return false
				}
				return !allowed(match, secret)
			}})
	}
	if c.Extend.UseDefault {
		def, err := defaultGitleaks()
		if err != nil {
			return nil, err
		}
		for _, r := range def {
			if !own[r.Name] && !slices.Contains(c.Extend.DisabledRules, r.Name) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

func allows(lists []allowlist) (func(match, secret string) bool, error) {
	type list struct {
		res       []*regexp.Regexp
		onMatch   bool
		stopWords []string
		all       bool
	}
	var ls []list
	for _, a := range lists {
		and := strings.EqualFold(a.Condition, "AND") || a.Condition == "&&"
		if and && len(a.Paths)+len(a.Commits) > 0 {
			continue // needs a file or a commit, so it never holds here
		}
		l := list{onMatch: a.RegexTarget == "match" || a.RegexTarget == "line", all: and}
		for _, p := range a.Regexes {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, err
			}
			l.res = append(l.res, re)
		}
		for _, w := range a.StopWords {
			l.stopWords = append(l.stopWords, strings.ToLower(w))
		}
		if len(l.res)+len(l.stopWords) > 0 {
			ls = append(ls, l)
		}
	}
	return func(match, secret string) bool {
		low := strings.ToLower(secret)
		for _, l := range ls {
			target := secret
			if l.onMatch {
				target = match
			}
			re := slices.ContainsFunc(l.res, func(r *regexp.Regexp) bool { return r.MatchString(target) })
			word := slices.ContainsFunc(l.stopWords, func(w string) bool { return strings.Contains(low, w) })
			if l.all && (re || len(l.res) == 0) && (word || len(l.stopWords) == 0) || !l.all && (re || word) {
				return true
			}
		}
		return false
	}, nil
}

// shannon is the entropy of s in bits per character.
func shannon(s string) float64 {
	n := map[rune]float64{}
	total := 0.0
	for _, r := range s {
		n[r]++
		total++
	}
	e := 0.0
	for _, c := range n {
		e -= c / total * math.Log2(c/total)
	}
	return e
}
