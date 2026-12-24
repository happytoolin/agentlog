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
	"regexp"
	"strings"
	"sync"

	"github.com/gen2brain/vpx/webp"
	check "golang.org/x/image/webp"
)

const (
	// What the base64 of a PNG and of a JPEG file starts with.
	pngStart  = "iVBORw0KGgo"
	jpegStart = "/9j/"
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

// shrinkImages stores the images in a line as WebP if that is smaller. It finds them by how
// they start, in data URLs and in fields of their own, also in JSON inside of strings.
func shrinkImages(s string) string {
	var b strings.Builder
	last := 0
	starts := find(s, []string{pngStart, jpegStart})
	for i := 0; ; {
		from, start := starts.next(i)
		if from < 0 {
			break
		}
		i = from + len(start)
		if from == 0 || s[from-1] != '"' && s[from-1] != ',' {
			continue // in the middle of other data
		}
		to := i
		for to < len(s) && base64Char[s[to]] {
			to++
		}
		if to-from < minImage {
			i = to
			continue
		}
		typ := typeOf(s, last, from, to)
		if typ == nil {
			i = to
			continue
		}
		small := webpOf(s[from:to])
		i = to
		if small == "" {
			continue
		}
		// The type stands before or after the image, or there is none.
		if typ[1] > 0 && typ[0] < from {
			b.WriteString(s[last:typ[0]] + "webp" + s[typ[1]:from] + small)
			last = to
		} else if typ[1] > 0 {
			b.WriteString(s[last:from] + small + s[to:typ[0]] + "webp")
			last, i = typ[1], typ[1]
		} else {
			b.WriteString(s[last:from] + small)
			last = to
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

var (
	dataURL   = regexp.MustCompile(`data:image/(png|jpe?g);base64,$`)
	mediaType = regexp.MustCompile(`\\*"(?:media_type|mediaType|mime_type|mimeType|type)\\*": ?\\*"image/(png|jpe?g)\\*"`)
	// generated is the field in which Codex has images that it made, without a type.
	generated = regexp.MustCompile(`"result\\*": ?\\*"$`)
)

// typeOf returns where the name of the format of the image in s[from:to] stands, such as png in
// image/png. It is {0, 0} for an image that needs none, and nil if the type is not clear: then
// the image stays as it is, because what reads it would take it for another format.
func typeOf(s string, last, from, to int) []int {
	const near = 400 // the other fields of an object with an image are short
	start := max(last, from-near)
	before := s[start:from]
	if s[from-1] == ',' {
		if m := dataURL.FindStringSubmatchIndex(before); m != nil {
			return []int{start + m[2], start + m[3]}
		}
		return nil
	}
	if !closes(s, to) {
		return nil
	}
	own := before
	if i := strings.LastIndexAny(own, "{}"); i >= 0 {
		own = own[i:]
	}
	if m := mediaType.FindAllStringSubmatchIndex(own, 2); len(m) == 1 {
		at := from - len(own)
		return []int{at + m[0][2], at + m[0][3]}
	} else if len(m) > 1 {
		return nil
	}
	after := s[to:min(len(s), to+near)]
	if i := strings.IndexAny(after, "{}"); i >= 0 {
		after = after[:i]
	}
	if m := mediaType.FindAllStringSubmatchIndex(after, 2); len(m) == 1 {
		return []int{to + m[0][2], to + m[0][3]}
	}
	if generated.MatchString(before) {
		return []int{0, 0}
	}
	return nil
}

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
func Prepare(raw string) {
	if active.Images {
		shrinkImages(raw)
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
	if turned(b) || bytes.Contains(b[:min(len(b), 4096)], []byte("acTL")) { // WebP would lose the rotation or the animation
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
	var n float64
	for i := step / 2; i < w*h; i += step {
		x, y := i%w, i/w
		p := want.Pix[want.PixOffset(x, y):]
		if alpha != nil {
			a := alpha.A[alpha.AOffset(x, y)]
			transparency += abs(float64(p[3]) - float64(a))
			if p[3] < 255 { // the colour of transparent pixels does not matter
				n++
				continue
			}
		} else if p[3] < 255 {
			return
		}
		r, g, b := float64(p[0]), float64(p[1]), float64(p[2])
		light += abs(16 + 0.257*r + 0.504*g + 0.098*b - float64(got.Y[got.YOffset(x, y)]))
		c := got.COffset(x, y)
		colour += abs(128 - 0.148*r - 0.291*g + 0.439*b - float64(got.Cb[c]))
		colour += abs(128 + 0.439*r - 0.368*g - 0.071*b - float64(got.Cr[c]))
		n++
	}
	return light / n, colour / n / 2, transparency / n, true
}

func abs(f float64) float64 { return max(f, -f) }

// turned reports whether a JPEG file says in its Exif data that it must be shown rotated.
func turned(b []byte) bool {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return false
	}
	for i := 2; i+4 <= len(b) && b[i] == 0xff && b[i+1] != 0xda; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if b[i+1] == 0xe1 && i+2+n <= len(b) && bytes.HasPrefix(b[i+4:], []byte("Exif\x00\x00")) {
			t := b[i+10 : i+2+n]
			if len(t) < 8 {
				return false
			}
			var o binary.ByteOrder = binary.BigEndian
			if t[0] == 'I' {
				o = binary.LittleEndian
			}
			at := int(o.Uint32(t[4:]))
			if at+2 > len(t) || at < 0 {
				return false
			}
			for e, k := at+2, int(o.Uint16(t[at:])); k > 0 && e+12 <= len(t); e, k = e+12, k-1 {
				if o.Uint16(t[e:]) == 0x0112 {
					return o.Uint16(t[e+8:]) > 1
				}
			}
			return false
		}
		i += 2 + n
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
