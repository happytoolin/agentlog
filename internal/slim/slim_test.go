package slim

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gen2brain/vpx/webp"
	"github.com/tidwall/gjson"
)

// screen draws something like a screenshot with photos: strong colours with a little noise, which
// PNG cannot store well, and rows of small dark marks.
func screen(w, h int, alpha uint8) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	r := rand.New(rand.NewPCG(1, 2))
	areas := [][3]int{{245, 245, 245}, {20, 30, 200}, {220, 40, 30}, {15, 160, 60}}
	mark := false
	for y := range h {
		for x := range w {
			if x%6 == 0 {
				mark = y%16 > 4 && y%16 < 12 && (x/6*7+y/16*5)%3 == 0
			}
			c := areas[(x*2/w)+2*(y*2/h)]
			if mark {
				c = [3]int{10, 10, 10}
			}
			n := r.IntN(9)
			m.SetNRGBA(x, y, color.NRGBA{uint8(c[0] + n), uint8(c[1] + n), uint8(c[2] + n), alpha})
		}
	}
	return m
}

func pngOf(t *testing.T, m image.Image) string {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func jpegOf(t *testing.T, m image.Image) string {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func use(t *testing.T, o Options) {
	t.Helper()
	Configure(o)
	t.Cleanup(func() { Configure(Options{}) })
}

// small is Line for an ordinary line.
func small(agent, raw string) string { return active.Line(agent, "any", raw) }

func quoted(s string) string { return strings.ReplaceAll(s, `"`, `\"`) }

func TestImages(t *testing.T) {
	use(t, Options{Images: true})
	p, j := pngOf(t, screen(400, 300, 255)), jpegOf(t, screen(400, 300, 255))
	for name, c := range map[string]struct{ line, typ, data string }{
		"codex":            {`{"payload":{"content":[{"type":"input_image","image_url":"data:image/png;base64,` + p + `","detail":"high"}]}}`, "payload.content.0.image_url", ""},
		"codex event":      {`{"payload":{"images":["data:image/jpeg;base64,` + j + `"]}}`, "payload.images.0", ""},
		"codex tool":       {`{"content":[{"type":"image","mimeType":"image/jpeg","data":"` + j + `"}]}`, "content.0.mimeType", "content.0.data"},
		"claude":           {`{"message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + j + `"}}]}}`, "message.content.0.source.media_type", "message.content.0.source.data"},
		"claude, spaces":   {`{"source": {"type": "base64", "media_type": "image/png", "data": "` + p + `"}}`, "source.media_type", "source.data"},
		"claude tool file": {`{"toolUseResult":{"type":"image","file":{"base64":"` + p + `","type":"image/png","originalSize":123}}}`, "toolUseResult.file.type", "toolUseResult.file.base64"},
		"pi":               {`{"content":[{"type":"image","data":"` + p + `","mimeType":"image/png"}]}`, "content.0.mimeType", "content.0.data"},
		"in a string":      {`{"output":"` + quoted(`{"url":"data:image/jpeg;base64,`+j+`"}`) + `"}`, "", ""},
		"a wrong type":     {`{"source":{"type":"base64","media_type":"image/png","data":"` + j + `"}}`, "source.media_type", "source.data"},
	} {
		got := small("claude", c.line)
		if len(got) >= len(c.line) || !gjson.Valid(got) || strings.Contains(got, pngStart) || strings.Contains(got, jpegStart) || strings.Contains(got, "image/png") || strings.Contains(got, "image/jpeg") {
			t.Errorf("%s: %d bytes from %d, valid %v: %.150s", name, len(got), len(c.line), gjson.Valid(got), got)
			continue
		}
		if c.data != "" {
			if v := gjson.Get(got, c.typ).String(); v != "image/webp" {
				t.Errorf("%s: type %q", name, v)
			}
			if v := gjson.Get(got, c.data).String(); !strings.HasPrefix(v, webpStart) {
				t.Errorf("%s: data %.40s", name, v)
			}
		} else if c.typ != "" {
			if v := gjson.Get(got, c.typ).String(); !strings.HasPrefix(v, "data:image/webp;base64,"+webpStart) {
				t.Errorf("%s: %.60s", name, v)
			}
		}
		if again := small("claude", got); again != got {
			t.Errorf("%s: changed a second time", name)
		}
	}
	// Images that differ in one pixel can become the same, but not the lines.
	one, two := screen(400, 300, 255), screen(400, 300, 255)
	two.Pix[0] ^= 1
	if a, b := small("claude", `{"url":"data:image/png;base64,`+pngOf(t, one)+`"}`), small("claude", `{"url":"data:image/png;base64,`+pngOf(t, two)+`"}`); a == b || len(gjson.Get(a, "agentlog_images").Array()) != 1 {
		t.Errorf("two lines became the same: %v", a == b)
	}
	for _, line := range []string{` {"url":"data:image/png;base64,` + p + `"} ` + "\n", `{"url":"data:image/png;base64,` + p + `","x":{}}`, `{"x":"}","url":"data:image/png;base64,` + p + `","y":"{\"agentlog_images\":1}"}`} {
		if got := small("claude", line); !gjson.Valid(got) || len(gjson.Get(got, "agentlog_images").Array()) != 1 || small("claude", got) != got {
			t.Errorf("the hash is not in its place: %.60s … %s", got, got[max(0, len(got)-80):])
		}
	}
	made := `{"payload":{"type":"image_generation_call","status":"done","revised_prompt":"a \"cat\"","result":"` + p + `"}}`
	if got := small("codex", made); !strings.HasPrefix(gjson.Get(got, "payload.result").String(), webpStart) || gjson.Get(got, "payload.revised_prompt").String() != `a "cat"` {
		t.Errorf("an image that Codex made: %.150s", got)
	}
	// Two images in one line, and text around them that must not change.
	line := fmt.Sprintf(`{"a":"é \" {","x":{"media_type":"image/png","data":"%s"},"b":[1,2],"y":{"data":"%s","media_type":"image/jpeg"},"c":"image/png"}`, p, j)
	got := small("claude", line)
	for path, want := range map[string]string{"a": `é " {`, "x.media_type": "image/webp", "b.1": "2", "y.media_type": "image/webp", "c": "image/png"} {
		if v := gjson.Get(got, path).String(); v != want {
			t.Errorf("%s is %q, want %q", path, v, want)
		}
	}
}

// chunk puts a chunk behind the header of a PNG file.
func chunk(t *testing.T, file, name string, data []byte) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(file)
	if err != nil {
		t.Fatal(err)
	}
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	c = append(append(c, name...), data...)
	c = binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
	const header = 8 + 12 + 13
	return base64.StdEncoding.EncodeToString(slices.Concat(b[:header], c, b[header:]))
}

func TestImagesThatStay(t *testing.T) {
	use(t, Options{Images: true})
	p, j := pngOf(t, screen(400, 300, 255)), jpegOf(t, screen(400, 300, 255))
	turned := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, 6, 0, 0, 0, 0, 0, 0}
	raw, _ := base64.StdEncoding.DecodeString(j)
	exif := append([]byte{0xff, 0xe1, 0, byte(8 + len(turned)), 'E', 'x', 'i', 'f', 0, 0}, turned...)
	comment := chunk(t, p, "tEXt", append([]byte("Comment\x00"), bytes.Repeat([]byte("long "), 1000)...))
	for name, line := range map[string]string{
		"no type":                     `{"data":"` + p + `"}`,
		"another type":                `{"media_type":"application/pdf","data":"` + p + `"}`,
		"two types":                   `{"type":"image/png","media_type":"image/jpeg","data":"` + p + `"}`,
		"type elsewhere":              `{"other":{"media_type":"image/png"},"data":"` + p + `"}`,
		"type around it":              `{"media_type":"image/png","other":{"data":"` + p + `"}}`,
		"another field":               `{"type":"image/png","thumbnail":"` + p + `"}`,
		"two images":                  `{"type":"image/png","thumbnail":"` + p + `","data":"` + p + `"}`,
		"an image and an URL":         `{"type":"image/png","preview":"data:image/gif;base64,AAAA","data":"` + p + `"}`,
		"result of a tool":            `{"type":"application/octet-stream","result":"` + p + `"}`,
		"result without type":         `{"result":"` + p + `"}`,
		"in JSON in a string":         `{"output":"` + quoted(`{"type":"image","data":"`+p+`","mimeType":"image/png"}`) + `"}`,
		"tiny":                        `{"media_type":"image/png","data":"` + pngOf(t, screen(20, 20, 255)) + `"}`,
		"cut off":                     `{"media_type":"image/png","data":"` + p[:len(p)/2] + `"}`,
		"damaged":                     `{"media_type":"image/png","data":"` + p[:3000] + strings.Repeat("AAAA", 500) + `"}`,
		"in other data":               `{"media_type":"image/png","data":"AAAA` + p + `"}`,
		"a JPEG with a filled marker": `{"media_type":"image/jpeg","data":"` + base64.StdEncoding.EncodeToString(slices.Concat(raw[:2], []byte{0xff}, exif, raw[2:])) + `"}`,
		"two images, one escaped":     `{"type":"image/png","thumbnail":"\u0069` + p[1:] + `","data":"` + p + `"}`,
		"two types, one escaped":      `{"type":"image/png","mimeType":"image\/jpeg","data":"` + p + `"}`,
		"an escaped name":             `{"type":"image/png","mimeT\u0079pe":"image/jpeg","data":"` + p + `"}`,
		"cut off after an image":      `["data:image/png;base64,` + p + `"`,
		"a list":                      `["data:image/png;base64,` + p + `","}"]`,
		"a list of objects":           `[{"url":"data:image/png;base64,` + p + `"},"} "]`,
		"a string":                    `"data:image/png;base64,` + p + `}"`,
		"done before":                 `{"url":"data:image/png;base64,` + p + `","agentlog_images":["0123456789abcdef"]}`,
		"a JPEG that is turned":       `{"media_type":"image/jpeg","data":"` + base64.StdEncoding.EncodeToString(slices.Concat(raw[:2], exif, raw[2:])) + `"}`,
		"a PNG that is turned":        `{"media_type":"image/png","data":"` + chunk(t, p, "eXIf", turned) + `"}`,
		"an animation":                `{"media_type":"image/png","data":"` + chunk(t, comment, "acTL", make([]byte, 8)) + `"}`,
		"a late animation":            `{"url":"data:image/png;base64,` + chunk(t, chunk(t, p, "acTL", make([]byte, 8)), "tEXt", bytes.Repeat([]byte("long "), 1000)) + `"}`,
		"not JSON":                    `{"media_type":"image/png","data":"` + p + `"`,
	} {
		if got := small("goose", line); got != line {
			t.Errorf("%s: changed to %.120s", name, got)
		}
	}
	if line := `{"url":"data:image/png;base64,` + comment + `"}`; small("any", line) == line {
		t.Error("a PNG with a comment stays, so the tests above say nothing")
	}
}

// The encoder takes the colours of a JPEG as they are, which are then wrong. If it gets such an
// image after all, the comparison has to notice.
func TestColours(t *testing.T) {
	for _, m := range []*image.NRGBA{screen(400, 300, 255), screen(401, 299, 255), screen(400, 300, 254), screen(400, 300, 120), screen(400, 300, 0)} {
		b, _ := base64.StdEncoding.DecodeString(pngOf(t, m))
		w := convert(b)
		if w == nil || !alike(m, w) {
			t.Fatalf("not converted with alpha %d: %d bytes", m.Pix[3], len(w))
		}
		wrong, black := image.NewNRGBA(m.Rect), image.NewNRGBA(m.Rect)
		for i, v := range m.Pix {
			if wrong.Pix[i], black.Pix[i] = v, v; i%4 < 3 {
				wrong.Pix[i], black.Pix[i] = uint8(16+int(v)*219/255), 0
			}
		}
		if m.Pix[3] > 0 && (alike(wrong, w) || alike(black, w)) {
			t.Errorf("other colours are taken for the same with alpha %d", m.Pix[3])
		}
	}
	// WebP stores colour at half the size, so narrow stripes run into each other.
	for _, alpha := range []uint8{255, 254, 128} {
		m := image.NewNRGBA(image.Rect(0, 0, 300, 200))
		for i := 0; i < len(m.Pix); i += 4 {
			c := [2][3]uint8{{250, 5, 5}, {2, 127, 2}}[i/4%300%2]
			m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = c[0], c[1], c[2], alpha
		}
		var w bytes.Buffer
		if err := webp.Encode(&w, m, webp.EncodeOptions{Quality: quality, Method: 4, Threads: 1}); err != nil {
			t.Fatal(err)
		}
		if alike(m, w.Bytes()) {
			t.Errorf("lost stripes are taken for the same with alpha %d", alpha)
		}
	}
}

// Rows of imports are recognized by their contents. If this fails after an update of the encoder,
// images that were imported before would come in again.
func TestTheEncoderGivesTheSameBytes(t *testing.T) {
	b, _ := base64.StdEncoding.DecodeString(pngOf(t, screen(400, 300, 255)))
	if got := hash(string(convert(b))); got != "ae018c03211dff2b" {
		t.Errorf("hash %s", got)
	}
}

// secret returns encrypted data: a Fernet token of Codex, or the signature of a thinking block.
func secret(seed uint64, token bool) string {
	r := rand.New(rand.NewPCG(seed, 9))
	b := make([]byte, 450)
	for i := range b {
		b[i] = byte(r.IntN(256))
	}
	if token {
		copy(b, []byte{0x80, 0, 0, 0})
		return base64.URLEncoding.EncodeToString(b)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestEncrypted(t *testing.T) {
	use(t, Options{Encrypted: true})
	x, y := secret(1, true), secret(2, false)
	gone, goneY := "[REMOVED:encrypted 600 "+hash(x)+"]", "[REMOVED:encrypted 600 "+hash(y)+"]"
	readable := strings.Repeat("readable/example/", 30)
	for _, c := range []struct{ agent, in, want string }{
		{"codex", `{"type":"reasoning","summary":[{"text":"why"}],"encrypted_content":"` + x + `"}`, `{"type":"reasoning","summary":[{"text":"why"}],"encrypted_content":"` + gone + `"}`},
		{"codex", `{"replacement_history":[{"type":"compaction","encrypted_content":"` + x + `"},{"encrypted_content":"` + x + `"}]}`, `{"replacement_history":[{"type":"compaction","encrypted_content":"` + gone + `"},{"encrypted_content":"` + gone + `"}]}`},
		{"claude", `{"content":[{"type":"thinking","thinking":"hm","signature": "` + y + `"}],"a":1}`, `{"content":[{"type":"thinking","thinking":"hm","signature": "` + goneY + `"}],"a":1}`},
		{"claude", `[{"signature":"` + y + `","type":"thinking"},{"type":"redacted_thinking","data":"` + y + `"}]`, `[{"signature":"` + goneY + `","type":"thinking"},{"type":"redacted_thinking","data":"` + goneY + `"}]`},
		{"pi", `{"type":"thinking","thinking":"","thinkingSignature":"` + quoted(`{"summary":"readable","encrypted_content":"`+x+`"}`) + `"}`, `{"type":"thinking","thinking":"","thinkingSignature":"` + quoted(`{"summary":"readable","encrypted_content":"`+gone+`"}`) + `"}`},
		// What only looks like it.
		{"claude", `{"type":"tool_result","signature":"` + y + `","file_signature":"` + y + `"}`, "same"},
		{"claude", `{"thinking":true,"signature":"` + y + `"}`, "same"},
		{"claude", `{"type":"thinking","signature":"` + readable + `"}`, "same"},
		{"claude", `{"type":"redacted_thinking","data":"` + readable + `"}`, "same"},
		{"claude", `{"toolUseResult":{"reasoningEncryptedContent":"` + readable + `","encrypted_content":"` + readable + `"}}`, "same"},
		{"codex", `{"type":"function","signature":"` + strings.Repeat("func a b ", 60) + `"}`, "same"},
		{"codex", `{"my_encrypted_content":"` + x + `"}`, "same"},
		{"codex", `{"encrypted_content":"` + y + `"}`, "same"},
		{"codex", `{"encrypted_content":"gAAAA short","data":"` + x + `"}`, "same"},
		{"claude", `{"type":"thinking","signature":"abc","thinking":"` + y + `"}`, "same"},
		{"claude", `{"text":"{\"type\":\"thinking\",\"signature\":\"` + y + `\"}"}`, "same"},
		{"claude", `{"type":"thinking","signature":"` + y, "same"}, // cut off
	} {
		got := small(c.agent, c.in)
		switch {
		case c.want == "same" && got != c.in, c.want != "same" && c.want != "" && got != c.want, c.want == "" && (!strings.Contains(got, "[REMOVED:encrypted ") || strings.Contains(got, x)):
			t.Errorf("%.80s\n got %.180s", c.in, got)
		}
		if small(c.agent, got) != got || gjson.Valid(c.in) != gjson.Valid(got) {
			t.Errorf("%.60s changed a second time, or is not JSON any more", c.in)
		}
	}
	if small("codex", `{"encrypted_content":"`+x+`"}`) == small("codex", `{"encrypted_content":"`+secret(3, true)+`"}`) {
		t.Error("two different lines became the same")
	}
}

func TestRequestLogs(t *testing.T) {
	const typ = "api-request-blob"
	line := `{"type":"` + typ + `","body":"everything again"}`
	if active.Line("claude", typ, line) != line || active.Text("claude", typ, "text") != "text" {
		t.Error("dropped without the setting")
	}
	use(t, Options{RequestLogs: true})
	want := `{"removed":"request log","type":"` + typ + `","bytes":53,"sha256":"` + hash(line) + `"}`
	got := active.Line("claude", typ, line)
	if got != want || !gjson.Valid(got) || active.Line("claude", typ, got) != got || active.Text("claude", typ, "text") != "" {
		t.Errorf("got %s", got)
	}
	if active.Line("claude", "user", line) != line || active.Line("codex", typ, line) != line || active.Text("claude", "user", "text") != "text" {
		t.Error("another line was dropped")
	}
}

func TestText(t *testing.T) {
	p := pngOf(t, screen(400, 300, 255))
	text := "made this:\n" + p + "\nand data:image/png;base64," + p + " end"
	if active.Text("codex", "any", text) != text {
		t.Error("changed without the setting")
	}
	use(t, Options{Images: true})
	want := fmt.Sprintf("made this:\n[image %d]\nand data:image/png;base64,[image %d] end", len(p), len(p))
	if got := active.Text("codex", "any", text); got != want || active.Text("codex", "any", got) != got {
		t.Errorf("got %.200s", got)
	}
	for _, s := range []string{"a path /9j/x and " + strings.Repeat("A", 3000) + pngStart, "/9j/" + strings.Repeat("user/manual/chapter/", 200)} {
		if active.Text("codex", "any", s) != s {
			t.Errorf("other text changed: %.60s", s)
		}
	}
}

func TestMarks(t *testing.T) {
	for _, o := range []Options{{}, {Encrypted: true}, {RequestLogs: true, Images: true}, {Encrypted: true, RequestLogs: true, Images: true}} {
		if got := FromMark(o.Mark()); got != o || (o.Mark() == "") == o.Enabled() {
			t.Errorf("%+v has the mark %q, which means %+v", o, o.Mark(), got)
		}
	}
}

func TestNothingByDefault(t *testing.T) {
	line := `{"type":"thinking","signature":"` + secret(4, false) + `","x":{"media_type":"image/png","data":"` + pngOf(t, screen(400, 300, 255)) + `"}}`
	if active.Enabled() || active.Line("claude", "api-request-blob", line) != line {
		t.Error("changed a line")
	}
}

// Whatever is in a line, the result is still JSON and does not change again.
func FuzzLine(f *testing.F) {
	t := &testing.T{}
	p := pngOf(t, screen(64, 64, 255))
	a, b := secret(1, true), secret(2, false)
	for _, s := range []string{`{"media_type":"image/png","data":"` + p + `"}`, `{"a":"data:image/png;base64,` + p + `"}`, `[{"type":"thinking","signature":"` + b + `"},1]`,
		`{"s":"{\"signature\":\"` + b + `\"}","encrypted_content":"` + a + `"}`, `{"type":"Extension","result":"` + p + `","b":[{"c":"\\"},null]}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		use(t, Options{Encrypted: true, Images: true})
		got := small("codex", s)
		if gjson.Valid(s) && !gjson.Valid(got) {
			t.Fatalf("not JSON any more: %.200s", got)
		}
		if len(got) > len(s)+len(s)/50 || small("codex", got) != got {
			t.Fatalf("%d bytes from %d, or changed again", len(got), len(s))
		}
		active.Text("codex", "any", s)
	})
}

// The time must grow with the length of a line, not with its square: compactions of Codex have
// thousands of encrypted fields in one line.
func TestLongLines(t *testing.T) {
	use(t, Options{Encrypted: true, Images: true})
	line := "[" + strings.Repeat(`{"encrypted_content":"`+strings.Repeat("gAAAA", 80)+`"},`, 60_000) + "0]" // 25 MB
	start := time.Now()
	got := small("codex", line)
	if n := strings.Count(got, "[REMOVED:encrypted 400 "); n != 60_000 || !gjson.Valid(got) {
		t.Errorf("%d fields dropped", n)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
