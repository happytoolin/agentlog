package slim

import (
	"slices"
	"strings"
)

// edit replaces a part of a text.
type edit struct {
	from, to int
	with     string
}

type edits []edit

func (e edits) apply(s string) string {
	if len(e) == 0 {
		return s
	}
	slices.SortFunc(e, func(a, b edit) int { return a.from - b.from })
	var b strings.Builder
	last := 0
	for _, x := range e {
		if x.from < last {
			continue
		}
		b.WriteString(s[last:x.from])
		b.WriteString(x.with)
		last = x.to
	}
	b.WriteString(s[last:])
	return b.String()
}

// field is a field of a JSON object with a string as its value: s[from:to], without the quotes.
type field struct {
	name     string
	from, to int
}

// get returns the value of a field.
func get(s string, fields []field, name string) (string, bool) {
	for _, f := range fields {
		if f.name == name {
			return s[f.from:f.to], true
		}
	}
	return "", false
}

// objects calls visit with the string fields of every object in a valid JSON text.
func objects(s string, visit func([]field)) {
	type frame struct {
		start  int // of its fields
		object bool
	}
	var fields []field
	var open []frame
	name, isName := "", false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			open = append(open, frame{len(fields), true})
			isName = true
		case '[':
			open = append(open, frame{len(fields), false})
			isName = false
		case '}', ']':
			f := open[len(open)-1]
			open = open[:len(open)-1]
			if f.object {
				visit(fields[f.start:])
			}
			fields, isName = fields[:f.start], false
		case ':':
			isName = false
		case ',':
			isName = open[len(open)-1].object
		case '"':
			from := i + 1
			to := from
			for {
				to += strings.IndexByte(s[to:], '"')
				n := 0
				for s[to-1-n] == '\\' {
					n++
				}
				if n%2 == 0 {
					break
				}
				to++
			}
			i = to
			if isName {
				name = s[from:to]
			} else if len(open) > 0 && open[len(open)-1].object {
				fields = append(fields, field{name, from, to})
			}
		}
	}
}
