package redact

import (
	"bytes"
	"encoding/json"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf8"
)

// words finds where the hints of the rules are in a text, in one pass over it and without
// regard to ASCII case (Aho-Corasick).
type words struct {
	next  [][256]int32
	out   [][]int // rules whose hint ends in a state
	rules int
}

func lower(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

func newWords(hints [][]string) *words {
	w := &words{next: make([][256]int32, 1), out: make([][]int, 1), rules: len(hints)}
	for rule, hs := range hints {
		for _, h := range hs {
			s := int32(0)
			for i := range len(h) {
				c := lower(h[i])
				if w.next[s][c] == 0 {
					w.next = append(w.next, [256]int32{})
					w.out = append(w.out, nil)
					w.next[s][c] = int32(len(w.next) - 1)
				}
				s = w.next[s][c]
			}
			w.out[s] = append(w.out[s], rule)
		}
	}
	// Turn the tree into an automaton: a missing step continues at the longest suffix.
	fail := make([]int32, len(w.next))
	var queue []int32
	for c := range 256 {
		if t := w.next[0][c]; t != 0 {
			queue = append(queue, t)
		}
	}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		w.out[s] = append(w.out[s], w.out[fail[s]]...)
		for c := range 256 {
			t := w.next[s][c]
			if t == 0 {
				w.next[s][c] = w.next[fail[s]][c]
				continue
			}
			fail[t] = w.next[fail[s]][c]
			queue = append(queue, t)
		}
	}
	for s := range w.next {
		for c := byte('A'); c <= 'Z'; c++ {
			w.next[s][c] = w.next[s][lower(c)]
		}
	}
	return w
}

// in returns, for every rule, where its hints end in text.
func (w *words) in(text string) [][]int {
	hit := make([][]int, w.rules)
	s := int32(0)
	for i := range len(text) {
		s = w.next[s][text[i]]
		for _, r := range w.out[s] {
			hit[r] = append(hit[r], i+1)
		}
	}
	return hit
}

// maxLen is the number of bytes the longest match of a pattern can have, or 0 without a limit.
func maxLen(pattern string) int {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0
	}
	n := longest(re)
	if n < 0 || n > 4000 {
		return 0
	}
	return n
}

func longest(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		return 4 * len(re.Rune)
	case syntax.OpCharClass:
		if n := len(re.Rune); n > 0 && re.Rune[n-1] < 0x80 {
			return 1
		}
		return 4
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return 4
	case syntax.OpStar, syntax.OpPlus:
		return -1
	case syntax.OpRepeat:
		n := longest(re.Sub[0])
		if n < 0 || re.Max < 0 {
			return -1
		}
		return n * re.Max
	case syntax.OpCapture, syntax.OpQuest:
		return longest(re.Sub[0])
	case syntax.OpConcat, syntax.OpAlternate:
		sum := 0
		for _, sub := range re.Sub {
			n := longest(sub)
			switch {
			case n < 0:
				return -1
			case re.Op == syntax.OpConcat:
				sum += n
			default:
				sum = max(sum, n)
			}
		}
		return sum
	}
	return 0
}

// matches finds the matches of c in s. at are the places of its hints: a match contains
// one, so only the text around them is searched if the length of a match has a limit.
func (c *compiled) matches(s string, at []int) [][]int {
	if c.at != nil {
		return c.matchesFrom(s, at)
	}
	if c.reach == 0 {
		return c.re().FindAllStringSubmatchIndex(s, -1)
	}
	var out [][]int
	for i, done := 0, 0; i < len(at); {
		from, to := max(at[i]-c.reach-1, done), at[i]+c.reach+1
		for i++; i < len(at) && at[i]-c.reach-1 <= to; i++ {
			to = at[i] + c.reach + 1
		}
		to = min(to, len(s))
		for _, m := range c.re().FindAllStringSubmatchIndex(s[from:to], -1) {
			// At the edge of the window an anchor can match where the text goes on.
			if (m[0] == 0 && from > 0) || (m[1] == to-from && to < len(s)) {
				continue
			}
			for j := range m {
				if m[j] >= 0 {
					m[j] += from
				}
			}
			out = append(out, m)
		}
		done = to
	}
	return out
}

// matchesFrom finds the same matches as the whole pattern does, by trying the anchored one
// at the places where a match can start.
func (c *compiled) matchesFrom(s string, at []int) [][]int {
	var out [][]int
	done := 0 // the end of the last match
	for _, end := range at {
		for _, n := range c.From {
			from := end - n
			if from < done {
				continue
			}
			before := from
			if c.Word {
				if before = wordBefore(s, from); before < 0 || before < done {
					continue
				}
			}
			m := c.at.FindStringSubmatchIndex(s[from:])
			if m == nil {
				continue
			}
			for i := range m {
				if m[i] >= 0 {
					m[i] += from
				}
			}
			if c.Word { // group 1 is what stands before the word, like in the whole pattern
				m = append([]int{before, m[1], before, from}, m[2:]...)
			}
			out = append(out, m)
			done = m[1]
			break
		}
	}
	return out
}

var escapeBefore = regexp.MustCompile(`(?:\\u[0-9A-Fa-f]{4}|(?:\x1b|\\u001[bB])\[[0-9;]*[mK])$`)

// wordBefore returns where the match of wordStart that ends at i starts, or -1.
func wordBefore(s string, i int) int {
	if i == 0 {
		return 0
	}
	switch b := s[i-1]; {
	case b >= utf8.RuneSelf:
		_, n := utf8.DecodeLastRuneInString(s[:i])
		return i - n
	case b == '_' || b == '-' || '0' <= b && b <= '9' || 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z':
		if i > 1 && s[i-2] == '\\' && strings.IndexByte("nrtbf", b) >= 0 {
			return i - 2
		}
		if m := escapeBefore.FindStringIndex(s[max(0, i-20):i]); m != nil {
			return max(0, i-20) + m[0]
		}
		return -1
	}
	return i - 1
}

// eachString calls fn with every string of a valid JSON text, decoded, and puts the
// result back where it differs. escaped says whether the string was written with escapes.
func eachString(s string, fn func(v string, escaped bool) string) string {
	return eachValue(s, func(v string, escaped, _ bool) string { return fn(v, escaped) })
}

// eachValue is eachString that also says whether the string is the name of a field.
func eachValue(s string, fn func(v string, escaped, isKey bool) string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		start, escaped := i, false
		for i++; s[i] != '"'; i++ {
			if s[i] == '\\' {
				escaped = true
				i++
			}
		}
		v := s[start+1 : i]
		if escaped && json.Unmarshal([]byte(s[start:i+1]), &v) != nil {
			continue
		}
		next := i + 1
		for next < len(s) && (s[next] == ' ' || s[next] == '\t' || s[next] == '\n' || s[next] == '\r') {
			next++
		}
		out := fn(v, escaped, next < len(s) && s[next] == ':')
		if out == v {
			continue
		}
		b.WriteString(s[last:start])
		var q bytes.Buffer
		enc := json.NewEncoder(&q)
		enc.SetEscapeHTML(false)
		enc.Encode(out)
		b.Write(bytes.TrimSpace(q.Bytes()))
		last = i + 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}
