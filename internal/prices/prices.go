// Package prices knows what a model call costs through the API of its maker.
//
// Prices change, so each model has a list of them with the day from which each was seen, and a
// call is priced as on its own day. The program comes with the prices up to its release, and
// Update adds what has changed since. The amounts are estimates: a subscription, a discount or
// another provider costs something else.
package prices

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Where prices come from. LiteLLM has every kind of price that is needed here; models.dev is
// for the models that it does not have.
const (
	liteLLMURL   = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	modelsDevURL = "https://models.dev/api.json"
)

// Rates are dollars for a million tokens: input, output, read from a cache, written to a cache,
// and written to a cache for an hour. A rate that is not known is negative.
type Rates [5]float64

const (
	in = iota
	out
	read
	write
	write1h
)

var unknown = Rates{-1, -1, -1, -1, -1}

// over returns r with the rates that x knows.
func (r Rates) over(x *Rates) Rates {
	if x != nil {
		for i, v := range x {
			if v >= 0 {
				r[i] = v
			}
		}
	}
	return r
}

// Price is everything that decides what a call to one model costs.
type Price struct {
	Rates    Rates   `json:"r"`
	Priority *Rates  `json:"p,omitempty"` // for the faster service tier of OpenAI
	Fast     float64 `json:"f,omitempty"` // fast mode of Claude costs this many times more
	Long     []Long  `json:"l,omitempty"` // for calls with a long context, shortest first
}

// Long are the rates of a call with more than From input tokens.
type Long struct {
	From     int64  `json:"n"`
	Rates    Rates  `json:"r"`
	Priority *Rates `json:"p,omitempty"`
}

// Call is what is billed for one model call.
type Call struct {
	Input    int64 // not from a cache, with what was written to one
	Cached   int64 // read from a cache
	Written  int64 // the part of Input that was written to a cache
	Written1 int64 // the part of Written that stays for an hour
	Output   int64
	Priority bool
	Fast     bool
	Many     bool // the tokens are of several calls, so they say nothing about a long context
}

// Cost returns the dollars for a call, and how many fewer they are than without a cache.
func (p *Price) Cost(c Call) (cost, saved float64) {
	r := p.Rates
	if c.Priority {
		r = r.over(p.Priority)
	}
	for _, l := range p.Long {
		if c.Input+c.Cached > l.From && !c.Many {
			r = r.over(&l.Rates)
			if c.Priority {
				r = r.over(l.Priority)
			}
		}
	}
	for i, other := range map[int]int{read: in, write: in} {
		if r[i] < 0 {
			r[i] = r[other]
		}
	}
	if r[write1h] < 0 {
		r[write1h] = r[write]
	}
	plain := float64(c.Input+c.Cached)*r[in] + float64(c.Output)*r[out]
	cost = float64(c.Input-c.Written)*r[in] + float64(c.Written-c.Written1)*r[write] + float64(c.Written1)*r[write1h] +
		float64(c.Cached)*r[read] + float64(c.Output)*r[out]
	times := 1e-6
	if c.Fast && p.Fast > 0 {
		times *= p.Fast
	}
	return cost * times, (plain - cost) * times
}

// Entry is a price and the first day on which it was seen.
type Entry struct {
	From  string `json:"from"` // YYYY-MM-DD
	Price Price  `json:"price"`
}

// History has the prices of each model, oldest first.
type History struct {
	Through string             `json:"through"` // the last day that it covers
	Models  map[string][]Entry `json:"models"`
}

//go:embed history.json
var embedded []byte

var modelDate = regexp.MustCompile(`-20\d{6}$`)

// Name is how a model is called here, without its provider, date and capitals, which agents
// write differently for one model.
func Name(m string) string {
	m = strings.TrimSuffix(strings.ToLower(m), "[1m]") // a longer context of the same model
	return modelDate.ReplaceAllString(m[strings.LastIndexByte(m, '/')+1:], "")
}

// At returns the price of a model on a day, or nil. Before the first known price, that one holds.
func (h *History) At(model, day string) *Price {
	es := h.Models[Name(model)]
	if len(es) == 0 {
		return nil
	}
	e := &es[0]
	for i := range es {
		if es[i].From <= day {
			e = &es[i]
		}
	}
	return &e.Price
}

// Add records the prices of a day, which must not be before the last one. It returns how many changed.
func (h *History) Add(day string, prices map[string]Price) int {
	n := 0
	for m, p := range prices {
		es := h.Models[m]
		if len(es) > 0 && reflect.DeepEqual(es[len(es)-1].Price, p) {
			continue
		}
		n++
		if len(es) > 0 && es[len(es)-1].From == day {
			es[len(es)-1].Price = p
			continue
		}
		h.Models[m] = append(es, Entry{day, p})
	}
	h.Through = max(h.Through, day)
	return n
}

func path(stateDir string) string { return filepath.Join(stateDir, "prices.json") }

// Load returns the prices that the program came with and those that Update found later.
func Load(stateDir string) (*History, error) {
	h := &History{Models: map[string][]Entry{}}
	if err := json.Unmarshal(embedded, h); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	var later History
	if err := json.Unmarshal(b, &later); err != nil {
		return nil, fmt.Errorf("%s: %w", path(stateDir), err)
	}
	for m, es := range later.Models {
		for _, e := range es {
			// A newer program can know more about the days before its release.
			old := h.Models[m]
			if len(old) > 0 && (e.From <= h.Through || reflect.DeepEqual(old[len(old)-1].Price, e.Price)) {
				continue
			}
			h.Models[m] = append(old, e)
		}
	}
	h.Through = max(h.Through, later.Through)
	return h, nil
}

// every is how old the prices get before Update asks again.
const every = 24 * time.Hour

// Update downloads the prices once a day and records what changed. Without force it does nothing
// when that was done in the last day.
func Update(ctx context.Context, stateDir string, force bool) (changed int, err error) {
	if fi, err := os.Stat(path(stateDir)); err == nil && !force && time.Since(fi.ModTime()) < every {
		return 0, nil
	}
	h, err := Load(stateDir)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var lite, dev []byte
	var errs [2]error
	var wg sync.WaitGroup
	wg.Go(func() { lite, errs[0] = get(ctx, liteLLMURL) })
	wg.Go(func() { dev, errs[1] = get(ctx, modelsDevURL) })
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		return 0, err
	}
	now, err := Parse(lite, dev)
	if err != nil {
		return 0, err
	}
	changed = h.Add(time.Now().UTC().Format("2006-01-02"), now)
	b, err := json.Marshal(h)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return 0, err
	}
	tmp := path(stateDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return 0, err
	}
	return changed, os.Rename(tmp, path(stateDir))
}

func get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "agentlog")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<20))
}

// The makers of models, as LiteLLM and models.dev call them. Other providers sell the same
// models at prices of their own. If two have a model, the first one counts.
var (
	liteMakers = []string{"anthropic", "openai", "deepseek", "zai", "xai", "moonshot", "gemini", "mistral", "minimax", "dashscope"}
	devMakers  = []string{"anthropic", "openai", "deepseek", "zai", "xai", "moonshotai", "google", "mistral", "minimax", "alibaba", "xiaomi", "opencode"}
)

// field is a price in LiteLLM's file: its kind, the length of the context, the service tier.
var field = regexp.MustCompile(`^(input_cost_per_token|output_cost_per_token|cache_read_input_token_cost|cache_creation_input_token_cost|cache_creation_input_token_cost_above_1hr)(?:_above_(\d+)k_tokens)?(_priority)?$`)

var kinds = map[string]int{"input_cost_per_token": in, "output_cost_per_token": out, "cache_read_input_token_cost": read,
	"cache_creation_input_token_cost": write, "cache_creation_input_token_cost_above_1hr": write1h}

// perMillion drops what floating point adds to a price.
func perMillion(v float64) float64 { return math.Round(v*1e12) / 1e6 }

// Parse reads the prices from LiteLLM's file, and from that of models.dev (which can be empty)
// for the models that the first does not have.
func Parse(lite, dev []byte) (map[string]Price, error) {
	if !gjson.ValidBytes(lite) || len(dev) > 0 && !gjson.ValidBytes(dev) {
		return nil, errors.New("the price list is not valid JSON")
	}
	found, rank := map[string]Price{}, map[string]int{}
	add := func(id string, maker int, p Price) {
		m := Name(id)
		if at, ok := rank[m]; maker < 0 || p.Rates[in] < 0 || p.Rates[out] < 0 || ok && at <= maker {
			return
		}
		found[m], rank[m] = p, maker
	}
	gjson.ParseBytes(lite).ForEach(func(id, x gjson.Result) bool {
		if mode := x.Get("mode").String(); mode != "chat" && mode != "responses" {
			return true
		}
		maker := slices.Index(liteMakers, x.Get("litellm_provider").String())
		// ft: and regional names (us/…) are other prices of a model.
		if id := id.String(); maker < 0 || strings.Contains(id, ":") || strings.Count(id, "/") > 1 || strings.Contains(id, "/") && !strings.HasPrefix(id, liteMakers[maker]+"/") {
			return true
		}
		add(id.String(), maker, litePrice(x))
		return true
	})
	if len(found) == 0 {
		return nil, errors.New("the price list has no models that agentlog knows")
	}
	n := len(liteMakers)
	gjson.ParseBytes(dev).ForEach(func(provider, x gjson.Result) bool {
		if i := slices.Index(devMakers, provider.String()); i >= 0 {
			x.Get("models").ForEach(func(id, m gjson.Result) bool {
				add(id.String(), n+i, devPrice(m.Get("cost")))
				return true
			})
		}
		return true
	})
	return found, nil
}

func litePrice(x gjson.Result) Price {
	p := Price{Rates: unknown, Fast: x.Get("provider_specific_entry.fast").Float()}
	long := map[int64]*Long{}
	x.ForEach(func(k, v gjson.Result) bool {
		m := field.FindStringSubmatch(k.String())
		if m == nil || v.Type != gjson.Number {
			return true
		}
		rates, priority := &p.Rates, &p.Priority
		if m[2] != "" {
			from, _ := strconv.ParseInt(m[2], 10, 64)
			from *= 1000
			if long[from] == nil {
				long[from] = &Long{From: from, Rates: unknown}
			}
			rates, priority = &long[from].Rates, &long[from].Priority
		}
		if m[3] != "" {
			if *priority == nil {
				r := unknown
				*priority = &r
			}
			rates = *priority
		}
		rates[kinds[m[1]]] = perMillion(v.Float())
		return true
	})
	for _, l := range long {
		p.Long = append(p.Long, *l)
	}
	slices.SortFunc(p.Long, func(a, b Long) int { return int(a.From - b.From) })
	return p
}

func devPrice(x gjson.Result) Price {
	rates := func(x gjson.Result) Rates {
		r := unknown
		for i, k := range []string{"input", "output", "cache_read", "cache_write"} {
			if v := x.Get(k); v.Type == gjson.Number {
				r[i] = v.Float()
			}
		}
		return r
	}
	p := Price{Rates: rates(x)}
	for _, t := range x.Get("tiers").Array() {
		if t.Get("tier.type").String() == "context" {
			p.Long = append(p.Long, Long{From: t.Get("tier.size").Int(), Rates: rates(t)})
		}
	}
	slices.SortFunc(p.Long, func(a, b Long) int { return int(a.From - b.From) })
	return p
}
