// Package slim makes stored lines smaller by giving up what is of no use in an archive:
// reasoning that only the provider can read, Claude Code's copies of its own API requests, and
// the last bit of sharpness of screenshots. Each is a setting of its own and off by default.
//
// The same line always gives the same result, and a result does not change again. So lines that
// are stored already can be made smaller in the same way as new ones, and repeats stay repeats.
// Different lines give different results: what is left out leaves its hash behind.
package slim

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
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

// Active are the options of this process.
func Active() Options { return active }

func (o Options) Enabled() bool { return o != Options{} }

// The parts of a mark. The first changes when Line does more than before to a line that it has
// already changed.
const (
	markVersion   = "2"
	markEncrypted = "encrypted"
	markRequests  = "requests"
	markImages    = "webp75"
)

// Mark identifies what was done to a stored file. Files with the current mark are done. It is
// empty when nothing is done.
func (o Options) Mark() string {
	if !o.Enabled() {
		return ""
	}
	m := markVersion
	if o.Encrypted {
		m += "+" + markEncrypted
	}
	if o.RequestLogs {
		m += "+" + markRequests
	}
	if o.Images {
		m += "+" + markImages
	}
	return m
}

// FromMark returns the options that a mark stands for.
func FromMark(mark string) Options {
	parts := strings.Split(mark, "+")
	return Options{Encrypted: slices.Contains(parts, markEncrypted), RequestLogs: slices.Contains(parts, markRequests), Images: slices.Contains(parts, markImages)}
}

// requestLogs are the types of the lines in which Claude Code logs its API requests. They repeat
// the conversation, which has lines of its own.
var requestLogs = []string{"api-request", "api-request-blob", "api-request-route", "api-request-shape", "call-started", "data-flow-records", "data-flow-incomplete"}

// Dropped reports whether the contents of such a line are dropped. The line itself stays, so
// that agentlog doctor can still tell that every line of a transcript is stored.
func (o Options) Dropped(agent, typ string) bool {
	return o.RequestLogs && agent == "claude" && slices.Contains(requestLogs, typ)
}

const removedLine = `{"removed":"request log",`

// Line returns the smaller form of a raw line.
func (o Options) Line(agent, typ, raw string) string {
	if o.Dropped(agent, typ) {
		if strings.HasPrefix(raw, removedLine) {
			return raw
		}
		return fmt.Sprintf(removedLine+`"type":%q,"bytes":%d,"sha256":"%s"}`, typ, len(raw), hash(raw))
	}
	var e edits
	if o.Images {
		e.dataURLs(raw)
	}
	if (o.Encrypted && hasSealed(raw) || o.Images && hasImage(raw)) && gjson.Valid(raw) {
		objects(raw, func(fields []field) {
			if o.Encrypted {
				e.sealed(raw, agent, fields)
			}
			if o.Images {
				e.image(raw, agent, fields)
			}
		})
	}
	return e.apply(raw)
}

// Text returns the smaller form of the text of a line. The image is in the line itself, and its
// data is of no use for searching.
func (o Options) Text(agent, typ, text string) string {
	if o.Dropped(agent, typ) {
		return ""
	}
	if !o.Images {
		return text
	}
	var e edits
	for from, to := range imageData(text) {
		e = append(e, edit{from, to, fmt.Sprintf("[image %d]", to-from)})
	}
	return e.apply(text)
}

// Candidate is a DuckDB condition that is true for every stored row that Line or Text changes,
// and for few others.
func (o Options) Candidate() string {
	c := []string{"false"}
	if o.RequestLogs {
		c = append(c, "agent = 'claude' AND type IN ('"+strings.Join(requestLogs, "', '")+"') AND (NOT starts_with(raw, '"+removedLine+"') OR text IS NOT NULL)")
	}
	if o.Encrypted {
		c = append(c, `regexp_matches(raw, '"(`+strings.Join(sealedNames, "|")+`)": ?"[A-Za-z0-9+/_=-]{300}') OR regexp_matches(raw, '"thinkingSignature": ?"[^"]')`)
	}
	if o.Images {
		data := `(` + pngStart + `|` + jpegStart + `)[A-Za-z0-9+/]{1000}`
		c = append(c, `regexp_matches(raw, '["\,]`+data+`') OR regexp_matches(text, '`+data+`')`)
	}
	return "(" + strings.Join(c, ") OR (") + ")"
}

// sealedNames are the names of fields with data that only the provider can read.
var sealedNames = []string{"encrypted_content", "reasoningEncryptedContent", "signature", "data"}

func hasSealed(raw string) bool {
	return strings.Contains(raw, `"encrypted_content"`) || strings.Contains(raw, `"reasoningEncryptedContent"`) || strings.Contains(raw, `"redacted_thinking"`) ||
		strings.Contains(raw, `ignature"`) && strings.Contains(raw, `"thinking"`)
}

// minSealed is the length from which such a value is dropped.
const minSealed = 300

var blob = regexp.MustCompile(`^[A-Za-z0-9+/_=-]+$`)

// sealed drops the encrypted values of an object. Names alone say little: the output of a tool
// can have a field signature too. So the rest of the object, or the value, has to fit.
func (e *edits) sealed(s, agent string, fields []field) {
	typ, _ := get(s, fields, "type")
	for _, f := range fields {
		v := s[f.from:f.to]
		if len(v) < minSealed || strings.HasPrefix(v, "[REMOVED:") {
			continue
		}
		ok := false
		switch f.name {
		case "encrypted_content": // Codex: a Fernet token
			ok = strings.HasPrefix(v, "gAAAA") && blob.MatchString(v)
		case "reasoningEncryptedContent": // OpenCode
			ok = blob.MatchString(v)
		case "signature": // Claude Code, and agents that use its format
			ok = typ == "thinking" && blob.MatchString(v)
		case "data":
			ok = typ == "redacted_thinking" && blob.MatchString(v)
		case "thinkingSignature": // pi, which also keeps the reasoning items of other providers here
			ok = typ == "thinking" && agent == "pi"
		}
		if ok {
			*e = append(*e, edit{f.from, f.to, fmt.Sprintf("[REMOVED:encrypted %d %s]", len(v), hash(v))})
		}
	}
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h[:8])
}
