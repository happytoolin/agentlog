// Package slim makes stored lines smaller by giving up what is of no use in an archive:
// reasoning that only the provider can read, Claude Code's copies of its own API requests, and
// the last bit of sharpness of screenshots. Each is a setting of its own and off by default.
//
// The same line always gives the same result, and a result does not change again. So lines that
// are stored already can be made smaller in the same way as new ones, and repeats stay repeats.
package slim

import (
	"fmt"
	"strconv"
	"strings"
)

// Options say what to give up.
type Options struct {
	Encrypted   bool // drop encrypted reasoning and signatures
	RequestLogs bool // drop the contents of request logs
	Images      bool // store PNG and JPEG images as WebP
}

var active Options

// Configure sets the options for this process.
func Configure(o Options) { active = o }

func Enabled() bool { return active != Options{} }

// Images reports whether images are converted.
func Images() bool { return active.Images }

// Mark identifies what was done to a stored file. Files with the current mark are done. Change
// the number when Line does more than before to a line that it has already changed. It is empty
// when nothing is done.
func Mark() string {
	if !Enabled() {
		return ""
	}
	m := "1"
	for _, o := range []struct {
		on   bool
		name string
	}{{active.Encrypted, "encrypted"}, {active.RequestLogs, "requests"}, {active.Images, "webp75"}} {
		if o.on {
			m += "+" + o.name
		}
	}
	return m
}

// requestLogs are the types of the lines in which Claude Code logs its API requests. They repeat
// the conversation, which has lines of its own.
var requestLogs = []string{"api-request", "api-request-blob", "api-request-route", "api-request-shape", "call-started", "data-flow-records", "data-flow-incomplete"}

// Dropped reports whether the contents of such a line are dropped. The line itself stays, so
// that agentlog doctor can still tell that every line of a transcript is stored.
func Dropped(agent, typ string) bool {
	if !active.RequestLogs || agent != "claude" {
		return false
	}
	for _, t := range requestLogs {
		if typ == t {
			return true
		}
	}
	return false
}

// DroppedSQL is Dropped as a DuckDB condition on a stored row.
func DroppedSQL() string {
	if !active.RequestLogs {
		return "false"
	}
	return "(agent = 'claude' AND coalesce(type, '') IN ('" + strings.Join(requestLogs, "', '") + "'))"
}

// Line returns the smaller form of a raw line.
func Line(agent, typ, raw string) string {
	if Dropped(agent, typ) {
		if strings.HasPrefix(raw, `{"removed":`) {
			return raw
		}
		return fmt.Sprintf(`{"removed":"request log","type":%q,"bytes":%d}`, typ, len(raw))
	}
	if active.Encrypted {
		raw = dropEncrypted(raw)
	}
	if active.Images {
		raw = shrinkImages(raw)
	}
	return raw
}

// Candidate is a DuckDB condition that is true for every stored row that Line changes, and for
// few others.
func Candidate() string {
	c := []string{"false"}
	if active.RequestLogs {
		c = append(c, DroppedSQL()+` AND NOT starts_with(raw, '{"removed":')`)
	}
	if active.Encrypted {
		c = append(c, `regexp_matches(raw, '(`+strings.Join(sealed, "|")+`)\\*": ?\\*"[A-Za-z0-9+/_=-]{`+strconv.Itoa(minSealed)+`}')`)
	}
	if active.Images {
		c = append(c, `regexp_matches(raw, '["\,](`+pngStart+`|`+jpegStart+`)[A-Za-z0-9+/]{1000}')`)
	}
	return "(" + strings.Join(c, ") OR (") + ")"
}

// sealed are the names of fields with data that only the provider can read. Codex and OpenCode
// keep encrypted reasoning, and Claude Code and pi a signature with the same inside.
var sealed = []string{"encrypted_content", "reasoningEncryptedContent", "signature", "thinkingSignature"}

// minSealed is the length from which such a value is dropped. A field with the name signature
// can also hold a real one, for example of a function in the output of a tool.
const minSealed = 300

func dropEncrypted(s string) string {
	var b strings.Builder
	last := 0
	names := find(s, sealed)
	for i := 0; ; {
		at, name := names.next(i)
		if at < 0 {
			break
		}
		i = at + len(name)
		from := value(s, i)
		if from < 0 {
			continue
		}
		to := from
		for to < len(s) && (base64Char[s[to]] || s[to] == '-' || s[to] == '_') {
			to++
		}
		if to-from < minSealed || !closes(s, to) {
			continue
		}
		b.WriteString(s[last:from])
		fmt.Fprintf(&b, "[REMOVED:encrypted %d]", to-from)
		i, last = to, to
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// finder finds several words in a text, in the order in which they stand there.
type finder struct {
	s     string
	words []string
	at    []int // where each word comes next: len(s) if it does not, -1 if that is not known
}

func find(s string, words []string) *finder {
	f := &finder{s, words, make([]int, len(words))}
	for i := range f.at {
		f.at[i] = -1
	}
	return f
}

// next returns the first place of a word from i on, or -1, and the word. i must not get smaller.
// Each word looks at the text only once, because a line can have thousands of them.
func (f *finder) next(i int) (int, string) {
	best := -1
	for w, word := range f.words {
		if f.at[w] < i {
			if at := strings.Index(f.s[i:], word); at < 0 {
				f.at[w] = len(f.s)
			} else {
				f.at[w] = i + at
			}
		}
		if f.at[w] < len(f.s) && (best < 0 || f.at[w] < f.at[best]) {
			best = w
		}
	}
	if best < 0 {
		return -1, ""
	}
	return f.at[best], f.words[best]
}

// value returns where the string value of the field starts whose name ends at i, or -1. In JSON
// that is itself in a string, the quotes have backslashes.
func value(s string, i int) int {
	quote := func() bool {
		for i < len(s) && s[i] == '\\' {
			i++
		}
		i++
		return i <= len(s) && s[i-1] == '"'
	}
	if !quote() || i >= len(s) || s[i] != ':' {
		return -1
	}
	if i++; i < len(s) && s[i] == ' ' {
		i++
	}
	if !quote() {
		return -1
	}
	return i
}

// closes reports whether a string value ends at i.
func closes(s string, i int) bool {
	for i < len(s) && s[i] == '\\' {
		i++
	}
	return i < len(s) && s[i] == '"'
}

var base64Char = func() (t [256]bool) {
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=" {
		t[c] = true
	}
	return t
}()
