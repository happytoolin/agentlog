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

// Parts returns every combination of the settings that are on, from none to all. A line can be
// stored in the form of each, when settings were switched on and off.
func (o Options) Parts() []Options {
	out := []Options{{}}
	for _, one := range []Options{{Encrypted: o.Encrypted}, {RequestLogs: o.RequestLogs}, {Images: o.Images}} {
		if !one.Enabled() {
			continue
		}
		for _, p := range out {
			out = append(out, Options{p.Encrypted || one.Encrypted, p.RequestLogs || one.RequestLogs, p.Images || one.Images})
		}
	}
	return out
}

// requestLogs are the types of the lines in which Claude Code logs its API requests. They repeat
// the conversation, which has lines of its own.
var requestLogs = []string{"api-request", "api-request-blob", "api-request-route", "api-request-shape", "call-started", "data-flow-records", "data-flow-incomplete"}

// Dropped reports whether the contents of such a line are dropped. The line itself stays, so
// that agentlog doctor can still tell that every line of a transcript is stored.
func (o Options) Dropped(agent, typ string) bool {
	return o.RequestLogs && agent == "claude" && slices.Contains(requestLogs, typ)
}

const removedLine = `{"removed":"request log","type":`

// kept are the fields of request logs that nothing else has: what a request was for, and when a
// tool really started. The names are those in the smaller form, the paths those in the log.
var kept = map[string][][2]string{
	"api-request":  {{"id", "id"}, {"querySource", "querySource"}, {"agentId", "agentId"}, {"model", "params.model"}, {"effort", "params.output_config.effort"}},
	"call-started": {{"toolUseId", "toolUseId"}, {"name", "name"}},
}

func removed(typ, raw string) string {
	if strings.HasPrefix(raw, removedLine) {
		return raw
	}
	out := fmt.Sprintf(removedLine+"%q", typ)
	if fields := kept[typ]; fields != nil && gjson.Valid(raw) {
		for _, f := range fields {
			if v := gjson.Get(raw, f[1]); v.Type == gjson.String && len(v.Raw) <= 200 {
				out += fmt.Sprintf(",%q:%s", f[0], v.Raw)
			}
		}
	}
	return out + "}"
}

// Forms returns the forms in which a line can be stored with these settings. Until December 2026
// nothing of a request log was kept.
func (o Options) Forms(agent, typ, raw string) []string {
	out := []string{o.Line(agent, typ, raw)}
	if o.Dropped(agent, typ) && kept[typ] != nil {
		out = append(out, fmt.Sprintf(removedLine+"%q}", typ))
	}
	return out
}

// Line returns the smaller form of a raw line.
func (o Options) Line(agent, typ, raw string) string {
	if o.Dropped(agent, typ) {
		return removed(typ, raw)
	}
	sealed, images := o.Encrypted && hasSealed(raw), o.Images && hasImage(raw) && canList(raw)
	if !sealed && !images || !gjson.Valid(raw) {
		return raw
	}
	var e edits
	var originals []string
	if images {
		originals = e.dataURLs(raw)
	}
	objects(raw, func(fields []field) {
		if sealed {
			e.sealed(raw, agent, fields)
		}
		if images {
			if h := e.image(raw, agent, fields); h != "" {
				originals = append(originals, h)
			}
		}
	})
	// Two images can look the same as WebP, but the lines were different.
	if len(originals) > 0 {
		end := strings.LastIndexByte(raw, '}')
		e = append(e, edit{end, end, `,` + imagesField + `["` + strings.Join(originals, `","`) + `"]`})
	}
	return e.apply(raw)
}

const imagesField = `"agentlog_images":`

// canList reports whether the hashes of images can be added to a line: it is an object, as all
// lines of transcripts are, and does not have them yet.
func canList(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && !gjson.Get(s, "agentlog_images").Exists()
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
		if random(text[from:to]) {
			e = append(e, edit{from, to, fmt.Sprintf("[image %d]", to-from)})
		}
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
		c = append(c, `regexp_matches(raw, '"(`+strings.Join(sealedNames, "|")+`)"\s*:\s*"[A-Za-z0-9+/_=-]{300}') OR regexp_matches(raw, '"thinkingSignature"\s*:.*gAAAA')`)
	}
	if o.Images {
		data := `(` + pngStart + `|` + jpegStart + `)[A-Za-z0-9+/]{1000}`
		c = append(c, `regexp_matches(raw, '["\,]`+data+`') OR regexp_matches(text, '`+data+`')`)
	}
	return "(" + strings.Join(c, ") OR (") + ")"
}

// sealedNames are the names of fields with data that only the provider can read.
var sealedNames = []string{"encrypted_content", "signature", "data", "geminiThoughtSignature"}

func hasSealed(raw string) bool {
	return strings.Contains(raw, `"encrypted_content"`) || strings.Contains(raw, `"redacted_thinking"`) ||
		strings.Contains(raw, `"geminiThoughtSignature"`) || strings.Contains(raw, `"redacted-reasoning"`) || strings.Contains(raw, `"signature"`) && strings.Contains(raw, `"reasoning"`) ||
		strings.Contains(raw, `ignature"`) && strings.Contains(raw, `"thinking"`)
}

// minSealed is the length from which such a value is dropped.
const minSealed = 300

var (
	blob = regexp.MustCompile(`^[A-Za-z0-9+/_-]+=*$`)
	// token is encrypted by Codex: a Fernet token, which always starts like this.
	token = regexp.MustCompile(`^gAAAA[A-Za-z0-9_-]+=*$`)
	// inside is such a token in JSON that is in a string.
	inside = regexp.MustCompile(`\\"encrypted_content\\"\s*:\s*\\"(gAAAA[A-Za-z0-9_-]{300,}=*)\\"`)
)

// random reports whether a long string looks like encoded data and not like words or paths,
// which use far fewer of the 64 characters.
func random(s string) bool {
	var seen [256]bool
	n := 0
	for i := range min(len(s), 3000) {
		if !seen[s[i]] {
			seen[s[i]] = true
			n++
		}
	}
	return n >= 40
}

// sealed drops the encrypted values of an object. Names alone say little: the output of a tool
// can have a field signature too. So the rest of the object, or the value, has to fit.
func (e *edits) sealed(s, agent string, fields []field) {
	typ, _ := get(s, fields, "type")
	for _, f := range fields {
		v := s[f.from:f.to]
		if len(v) < minSealed {
			continue
		}
		ok := false
		switch f.name {
		case "encrypted_content": // Codex
			ok = random(v) && token.MatchString(v)
		case "signature": // Claude Code, and agents that use its format
			ok = (typ == "thinking" || typ == "reasoning" && agent == "cursor") && random(v) && blob.MatchString(v)
		case "data":
			ok = (typ == "redacted_thinking" || typ == "redacted-reasoning" && agent == "cursor") && random(v) && blob.MatchString(v)
		case "geminiThoughtSignature":
			ok = agent == "cursor" && random(v) && blob.MatchString(v)
		case "thinkingSignature": // pi keeps the whole reasoning item of Codex here, with its summary
			if typ == "thinking" && agent == "pi" {
				for _, m := range inside.FindAllStringSubmatchIndex(v, -1) {
					*e = append(*e, edit{f.from + m[2], f.from + m[3], sealedNote(v[m[2]:m[3]])})
				}
			}
		}
		if ok {
			*e = append(*e, edit{f.from, f.to, sealedNote(v)})
		}
	}
}

func sealedNote(v string) string { return fmt.Sprintf("[REMOVED:encrypted %d %s]", len(v), hash(v)) }

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h[:8])
}
