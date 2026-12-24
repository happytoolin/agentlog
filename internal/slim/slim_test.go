package slim

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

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

const webpStart = "UklGR"

func TestImages(t *testing.T) {
	use(t, Options{Images: true})
	p, j := pngOf(t, screen(400, 300, 255)), jpegOf(t, screen(400, 300, 255))
	quoted := func(s string) string { return strings.ReplaceAll(s, `"`, `\"`) }
	for name, c := range map[string]struct{ line, typ, data string }{
		"codex":            {`{"payload":{"content":[{"type":"input_image","image_url":"data:image/png;base64,` + p + `","detail":"high"}]}}`, "payload.content.0.image_url", ""},
		"codex event":      {`{"payload":{"images":["data:image/jpeg;base64,` + j + `"]}}`, "payload.images.0", ""},
		"claude":           {`{"message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + j + `"}}]}}`, "message.content.0.source.media_type", "message.content.0.source.data"},
		"claude, spaces":   {`{"source": {"type": "base64", "media_type": "image/png", "data": "` + p + `"}}`, "source.media_type", "source.data"},
		"claude tool file": {`{"toolUseResult":{"type":"image","file":{"base64":"` + p + `","type":"image/png","originalSize":123}}}`, "toolUseResult.file.type", "toolUseResult.file.base64"},
		"pi":               {`{"content":[{"type":"image","data":"` + p + `","mimeType":"image/png"}]}`, "content.0.mimeType", "content.0.data"},
		"in a string":      {`{"output":"` + quoted(`[{"type":"image","data":"`+p+`","mimeType":"image/png"},{"url":"data:image/jpeg;base64,`+j+`"}]`) + `"}`, "", ""},
	} {
		got := Line("any", "any", c.line)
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
		if again := Line("any", "any", got); again != got {
			t.Errorf("%s: changed a second time", name)
		}
	}
	// Two images in one line, and text around them that must not change.
	line := fmt.Sprintf(`{"a":"é \" {","x":{"media_type":"image/png","data":"%s"},"b":[1,2],"y":{"data":"%s","media_type":"image/jpeg"},"c":"image/png"}`, p, j)
	got := Line("any", "any", line)
	for path, want := range map[string]string{"a": `é " {`, "x.media_type": "image/webp", "b.1": "2", "y.media_type": "image/webp", "c": "image/png"} {
		if v := gjson.Get(got, path).String(); v != want {
			t.Errorf("%s is %q, want %q", path, v, want)
		}
	}
}

func TestImagesThatStay(t *testing.T) {
	use(t, Options{Images: true})
	p := pngOf(t, screen(400, 300, 255))
	small := pngOf(t, screen(20, 20, 255))
	raw, _ := base64.StdEncoding.DecodeString(jpegOf(t, screen(400, 300, 255)))
	exif := []byte{0xff, 0xe1, 0, 34, 'E', 'x', 'i', 'f', 0, 0, 'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, 6, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(exif[2:], uint16(len(exif)-2))
	rotated := base64.StdEncoding.EncodeToString(append(append(append([]byte{}, raw[:2]...), exif...), raw[2:]...))
	for name, line := range map[string]string{
		"no type":        `{"data":"` + p + `"}`,
		"another type":   `{"media_type":"application/pdf","data":"` + p + `"}`,
		"two types":      `{"type":"image/png","media_type":"image/jpeg","data":"` + p + `"}`,
		"type elsewhere": `{"other":{"media_type":"image/png"},"data":"` + p + `"}`,
		"small":          `{"media_type":"image/png","data":"` + small + `"}`,
		"cut off":        `{"media_type":"image/png","data":"` + p[:len(p)/2] + `"}`,
		"damaged":        `{"media_type":"image/png","data":"` + p[:3000] + strings.Repeat("AAAA", 500) + `"}`,
		"in other data":  `{"media_type":"image/png","data":"AAAA` + p + `"}`,
		"rotated":        `{"media_type":"image/jpeg","data":"` + rotated + `"}`,
	} {
		if got := Line("any", "any", line); got != line {
			t.Errorf("%s: changed to %.120s", name, got)
		}
	}
}

// The encoder takes the colours of a JPEG as they are, which are then wrong. If it gets such an
// image after all, the comparison has to notice.
func TestColours(t *testing.T) {
	for _, m := range []*image.NRGBA{screen(400, 300, 255), screen(401, 299, 255), screen(400, 300, 120)} {
		b, _ := base64.StdEncoding.DecodeString(pngOf(t, m))
		w := convert(b)
		if w == nil || !alike(m, w) {
			t.Fatalf("not converted: %d bytes", len(w))
		}
		wrong := image.NewNRGBA(m.Rect)
		for i, v := range m.Pix {
			if wrong.Pix[i] = v; i%4 < 3 {
				wrong.Pix[i] = uint8(16 + int(v)*219/255)
			}
		}
		if m.Pix[3] == 255 && alike(wrong, w) {
			t.Error("colours in another range are taken for the same")
		}
	}
}

func TestEncrypted(t *testing.T) {
	use(t, Options{Encrypted: true})
	x := strings.Repeat("gAAAAABo_-x9", 50) + "=="
	for in, want := range map[string]string{
		`{"type":"reasoning","summary":[{"text":"why"}],"encrypted_content":"` + x + `"}`: `{"type":"reasoning","summary":[{"text":"why"}],"encrypted_content":"[REMOVED:encrypted 602]"}`,
		`{"thinking":"hm","signature": "` + x + `","a":1}`:                                `{"thinking":"hm","signature": "[REMOVED:encrypted 602]","a":1}`,
		`{"s":"{\"signature\":\"` + x + `\"}"}`:                                           `{"s":"{\"signature\":\"[REMOVED:encrypted 602]\"}"}`,
		`{"signature":"func Line(agent, typ, raw string) string"}`:                        "",
		`{"signature":"` + strings.Repeat("func a b ", 60) + `"}`:                         "",
		`{"signature":"abc","encrypted_content":null}`:                                    "",
		`{"text":"the signature: ` + x + `"}`:                                             "",
		`{"signature":"` + x:                                                              "", // cut off
	} {
		if want == "" {
			want = in
		}
		got := Line("any", "any", in)
		if got != want {
			t.Errorf("%.60s\n got %.140s\nwant %.140s", in, got, want)
		}
		if Line("any", "any", got) != got {
			t.Errorf("%.60s changed a second time", in)
		}
	}
}

func TestRequestLogs(t *testing.T) {
	line := `{"type":"api-request-blob","body":"everything again"}`
	if Line("claude", "api-request-blob", line) != line || Dropped("claude", "api-request-blob") {
		t.Error("dropped without the setting")
	}
	use(t, Options{RequestLogs: true})
	want := `{"removed":"request log","type":"api-request-blob","bytes":53}`
	got := Line("claude", "api-request-blob", line)
	if got != want || !gjson.Valid(got) || Line("claude", "api-request-blob", got) != got {
		t.Errorf("got %s", got)
	}
	if Line("claude", "user", line) != line || Line("codex", "api-request-blob", line) != line {
		t.Error("another line was dropped")
	}
}

func TestNothingByDefault(t *testing.T) {
	line := `{"encrypted_content":"` + strings.Repeat("A", 999) + `","media_type":"image/png","data":"` + pngOf(t, screen(400, 300, 255)) + `"}`
	if Enabled() || Line("claude", "api-request-blob", line) != line {
		t.Error("changed a line")
	}
}

// Whatever is in a line, the result is still JSON, does not change again, and holds the rest.
func FuzzLine(f *testing.F) {
	p := pngOf(f2t(f), screen(64, 64, 255))
	for _, s := range []string{`{"media_type":"image/png","data":"` + p + `"}`, `{"a":"data:image/png;base64,` + p + `"}`, `{"signature":"` + strings.Repeat("A", 400) + `"}`,
		`{"s":"{\"signature\":\"` + strings.Repeat("A", 400) + `\"}"}`, `{"result":"` + p + `"}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		use(t, Options{Encrypted: true, Images: true})
		got := Line("any", "any", s)
		if gjson.Valid(s) && !gjson.Valid(got) {
			t.Fatalf("not JSON any more: %.200s", got)
		}
		if len(got) > len(s) || Line("any", "any", got) != got {
			t.Fatalf("%d bytes from %d, or changed again", len(got), len(s))
		}
	})
}

func f2t(f *testing.F) *testing.T { return &testing.T{} }

// The time must grow with the length of a line, not with its square: compactions of Codex have
// thousands of encrypted fields in one line.
func TestLongLines(t *testing.T) {
	use(t, Options{Encrypted: true, Images: true})
	one := `{"encrypted_content":"` + strings.Repeat("gAAA", 100) + `"},`
	line := "[" + strings.Repeat(one, 60_000) + "0]" // 25 MB
	start := time.Now()
	got := Line("codex", "compacted", line)
	if n := strings.Count(got, "[REMOVED:encrypted 400]"); n != 60_000 || !gjson.Valid(got) {
		t.Errorf("%d fields dropped", n)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
