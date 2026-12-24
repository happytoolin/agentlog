package slim

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"iter"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/gen2brain/vpx/webp"
	check "golang.org/x/image/webp"
)

const (
	// What the base64 of a PNG and of a JPEG file starts with.
	pngStart  = "iVBORw0KGgo"
	jpegStart = "/9j/"
	webpStart = "UklGR"
	// minImage is the length of the base64 from which an image is worth the work.
	minImage = 2000
	quality  = 75
	// maxSide is the most that WebP can hold, and maxPixels what is decoded at all.
	maxSide   = 16383
	maxPixels = 50_000_000
	// Measured on 300 real images: right ones differ by up to 3.4, and with colours in the wrong
	// range most differ by 12 or more.
	maxLight  = 5
	maxColour = 5
)

// hasImage reports whether a string in s can start with an image.
func hasImage(s string) bool {
	return strings.Contains(s, `"`+pngStart) || strings.Contains(s, `"`+jpegStart) ||
		strings.Contains(s, ";base64,"+pngStart) || strings.Contains(s, ";base64,"+jpegStart)
}

// imageData goes through the base64 of images in s.
func imageData(s string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		starts := find(s, []string{pngStart, jpegStart})
		for i := 0; ; {
			from, start := starts.next(i)
			if from < 0 {
				return
			}
			to := from + len(start)
			// Not in the middle of other data. The next byte of a JPEG file is a marker, from 0xc0 on.
			if from > 0 && base64Char[s[from-1]] || start == jpegStart && !strings.ContainsRune("wxyz0123456789+/", rune(s[min(to, len(s)-1)])) {
				i = to
				continue
			}
			for to < len(s) && base64Char[s[to]] {
				to++
			}
			if i = to; to-from >= minImage && !yield(from, to) {
				return
			}
		}
	}
}

var dataURL = regexp.MustCompile(`data:image/(png|jpe?g);base64,$`)

// dataURLs converts the images in data URLs. These say themselves what they are, so they can be
// anywhere, also in JSON inside of a string. It returns the hashes of the originals.
func (e *edits) dataURLs(s string) (originals []string) {
	for from, to := range imageData(s) {
		start := max(0, from-30)
		m := dataURL.FindStringSubmatchIndex(s[start:from])
		if m == nil {
			continue
		}
		if small := webpOf(s[from:to]); small != "" {
			*e = append(*e, edit{start + m[2], start + m[3], "webp"}, edit{from, to, small})
			originals = append(originals, hash(s[from:to]))
		}
	}
	return originals
}

var (
	typeNames = []string{"media_type", "mediaType", "mime_type", "mimeType", "type"}
	pngOrJPEG = regexp.MustCompile(`^image/(png|jpe?g)$`)
	// generated are the types of the objects in which Codex has images that it made.
	generated = []string{"image_generation_call", "image_generation_end", "imageGeneration", "Extension"}
)

// image converts the image of an object like {"media_type": "image/png", "data": "…"}. Its type is
// in another field, so it must be clear which image that field is about: there has to be one of
// each. Otherwise what reads the line would take the image for something else. It returns the hash
// of the original, or "" if there is nothing to convert.
func (e *edits) image(s, agent string, fields []field) string {
	var data, typ []field
	for _, f := range fields {
		if strings.Contains(f.name, `\`) {
			return ""
		}
		v := f.text(s)
		if strings.HasPrefix(v, pngStart) || strings.HasPrefix(v, jpegStart) || strings.HasPrefix(v, "data:") || strings.HasPrefix(v, webpStart) {
			data = append(data, f)
		} else if slices.Contains(typeNames, f.name) && strings.Contains(v, "/") {
			typ = append(typ, f)
		}
	}
	if len(data) != 1 || strings.HasPrefix(s[data[0].from:], "data:") {
		return ""
	}
	d := data[0]
	switch {
	case len(typ) == 1 && (d.name == "data" || d.name == "base64") && pngOrJPEG.MatchString(s[typ[0].from:typ[0].to]):
	case len(typ) == 0 && d.name == "result" && agent == "codex":
		if t, _ := get(s, fields, "type"); !slices.Contains(generated, t) {
			return ""
		}
	default:
		return ""
	}
	v := s[d.from:d.to]
	if len(v) < minImage || strings.HasPrefix(v, webpStart) {
		return ""
	}
	small := webpOf(v)
	if small == "" {
		return ""
	}
	*e = append(*e, edit{d.from, d.to, small})
	if len(typ) == 1 {
		*e = append(*e, edit{typ[0].from, typ[0].to, "image/webp"})
	}
	return hash(v)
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

var base64Char = func() (t [256]bool) {
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=" {
		t[c] = true
	}
	return t
}()

// webpOf returns the base64 of the image as WebP, or "" if it should stay as it is.
func webpOf(data string) string {
	key := sha256.Sum256([]byte(data))
	v, finish := done.get(key)
	if finish == nil {
		return v
	}
	defer func() { finish(v) }()
	if b, err := base64.StdEncoding.DecodeString(data); err == nil {
		if w := convert(b); w != nil {
			if s := base64.StdEncoding.EncodeToString(w); len(s) < len(data) {
				v = s
			}
		}
	}
	return v
}

// Prepare converts the images in a line and keeps the results for a call of Line that follows
// soon. Unlike Line in DuckDB, it can run for many lines at the same time.
func (o Options) Prepare(agent, typ, raw string) {
	if o.Images && !o.Dropped(agent, typ) {
		Options{Images: true}.Line(agent, typ, raw)
	}
}

// convert encodes a PNG or JPEG file as WebP. It returns nil if the result would not be smaller,
// would lose more than sharpness, or does not look like the original.
func convert(b []byte) (out []byte) {
	defer func() {
		if recover() != nil { // damaged images must not stop a backup
			out = nil
		}
	}()
	c, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || c.Width < 1 || c.Height < 1 || c.Width > maxSide || c.Height > maxSide || c.Width*c.Height > maxPixels {
		return nil
	}
	if moves(b) { // WebP would lose the rotation or the animation
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	// Always from RGB: the encoder takes the colours of a JPEG as they are, but WebP has another
	// range for them, so they would come out wrong.
	rgb := image.NewNRGBA(image.Rect(0, 0, c.Width, c.Height))
	draw.Draw(rgb, rgb.Rect, img, img.Bounds().Min, draw.Src)
	var w bytes.Buffer
	if err := webp.Encode(&w, rgb, webp.EncodeOptions{Quality: quality, Method: 4, Threads: 1}); err != nil || w.Len() >= len(b) {
		return nil
	}
	if !alike(rgb, w.Bytes()) {
		return nil
	}
	return w.Bytes()
}

// alike decodes the new image with another decoder and compares colours. The original is gone
// afterwards, so a mistake of the encoder must not go unnoticed.
func alike(want *image.NRGBA, file []byte) bool {
	light, colour, alpha, ok := difference(want, file)
	return ok && light < maxLight && colour < maxColour && alpha < 3
}

// difference returns how far the brightness, the colours and the transparency of the pixels are
// from the original on average, of 255.
func difference(want *image.NRGBA, file []byte) (light, colour, transparency float64, ok bool) {
	img, err := check.Decode(bytes.NewReader(file))
	if err != nil || img.Bounds().Dx() != want.Rect.Dx() || img.Bounds().Dy() != want.Rect.Dy() {
		return
	}
	var got *image.YCbCr
	var alpha *image.NYCbCrA
	switch m := img.(type) {
	case *image.YCbCr:
		got = m
	case *image.NYCbCrA:
		got, alpha = &m.YCbCr, m
	default:
		return
	}
	w, h := want.Rect.Dx(), want.Rect.Dy()
	step := max(1, w*h/60_000)
	var pixels, seen float64
	for i := step / 2; i < w*h; i += step {
		x, y := i%w, i/w
		p := want.Pix[want.PixOffset(x, y):]
		if alpha != nil {
			a := alpha.A[alpha.AOffset(x, y)]
			transparency += abs(float64(p[3]) - float64(a))
		} else if p[3] < 255 {
			return
		}
		pixels++
		o := float64(p[3]) / 255 // a color counts as much as it can be seen
		r, g, b := float64(p[0]), float64(p[1]), float64(p[2])
		light += o * abs(16+0.257*r+0.504*g+0.098*b-float64(got.Y[got.YOffset(x, y)]))
		c := got.COffset(x, y)
		colour += o * abs(128-0.148*r-0.291*g+0.439*b-float64(got.Cb[c]))
		colour += o * abs(128+0.439*r-0.368*g-0.071*b-float64(got.Cr[c]))
		seen += o
	}
	seen = max(seen, 1)
	return light / seen, colour / seen / 2, transparency / max(pixels, 1), true
}

func abs(f float64) float64 { return max(f, -f) }

// moves reports whether a PNG file is animated, or a PNG or JPEG file says in its Exif data that
// it must be shown rotated.
func moves(b []byte) bool {
	if bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		for i := 8; i+12 <= len(b); {
			n := int(binary.BigEndian.Uint32(b[i:]))
			if n < 0 || i+12+n > len(b) {
				return false
			}
			switch string(b[i+4 : i+8]) {
			case "acTL":
				return true
			case "eXIf":
				if rotated(b[i+8 : i+8+n]) {
					return true
				}
			}
			i += 12 + n
		}
		return false
	}
	// Decoders read JPEG files whose segments are not quite in order, so look for the data itself.
	const exif = "Exif\x00\x00"
	for head := b; ; {
		i := bytes.Index(head, []byte(exif))
		if i < 0 {
			return false
		}
		if head = head[i+len(exif):]; rotated(head) {
			return true
		}
	}
}

// rotated reads the orientation from Exif data, which has the form of a TIFF file.
func rotated(t []byte) bool {
	if len(t) < 8 {
		return false
	}
	var o binary.ByteOrder = binary.BigEndian
	if t[0] == 'I' {
		o = binary.LittleEndian
	}
	at := int(o.Uint32(t[4:]))
	if at < 0 || at+2 > len(t) {
		return false
	}
	for e, k := at+2, int(o.Uint16(t[at:])); k > 0 && e+12 <= len(t); e, k = e+12, k-1 {
		if o.Uint16(t[e:]) == 0x0112 {
			return o.Uint16(t[e+8:]) > 1
		}
	}
	return false
}

// recent keeps the last results: agents write the same screenshot on several lines, which stand
// close to each other in transcripts and next to each other in merged files.
type recent struct {
	mu    sync.Mutex
	at    map[[32]byte]*list.Element
	order list.List
	size  int
	busy  map[[32]byte]chan struct{} // closed when the result is there
}

type result struct {
	key [32]byte
	v   string
}

const maxRecent = 128 << 20

var done = recent{at: map[[32]byte]*list.Element{}, busy: map[[32]byte]chan struct{}{}}

// get returns the result for k. If there is none yet, the caller has to find it, and hands it
// to finish; others that ask for it wait until then.
func (r *recent) get(k [32]byte) (v string, finish func(string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		if e, ok := r.at[k]; ok {
			r.order.MoveToFront(e)
			return e.Value.(result).v, nil
		}
		wait, ok := r.busy[k]
		if !ok {
			break
		}
		r.mu.Unlock()
		<-wait
		r.mu.Lock()
	}
	wait := make(chan struct{})
	r.busy[k] = wait
	return "", func(v string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.at[k] = r.order.PushFront(result{k, v})
		for r.size += len(v) + 100; r.size > maxRecent; {
			e := r.order.Back()
			old := e.Value.(result)
			r.order.Remove(e)
			delete(r.at, old.key)
			r.size -= len(old.v) + 100
		}
		delete(r.busy, k)
		close(wait)
	}
}
