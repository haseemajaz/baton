package usage

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// Price is USD per million tokens. Known=false means "tokens only, no USD".
type Price struct {
	In      float64 `toml:"in"`
	Out     float64 `toml:"out"`
	Write5m float64 `toml:"write5m"`
	Write1h float64 `toml:"write1h"`
	Read    float64 `toml:"read"`
	Known   bool    `toml:"known"`
}

// Prices maps a model-ID prefix to its price.
type Prices map[string]Price

// Lookup returns the price of the longest prefix matching model.
func (p Prices) Lookup(model string) (Price, bool) {
	best, found := "", false
	for k := range p {
		if strings.HasPrefix(model, k) && (!found || len(k) > len(best)) {
			best, found = k, true
		}
	}
	if !found {
		return Price{}, false
	}
	return p[best], true
}

// Cost is the API-equivalent USD of r; known is false when r's model has no
// known price.
func Cost(r Record, p Prices) (usd float64, known bool) {
	pr, ok := p.Lookup(r.Model)
	if !ok || !pr.Known {
		return 0, false
	}
	return pr.cost(r.Input, r.Output, r.CacheWrite5m, r.CacheWrite1h, r.CacheRead), true
}

func (pr Price) cost(in, out, w5, w1, rd int64) float64 {
	return (float64(in)*pr.In + float64(out)*pr.Out + float64(w5)*pr.Write5m +
		float64(w1)*pr.Write1h + float64(rd)*pr.Read) / 1e6
}

func price(in, out, read float64) Price {
	if read == 0 {
		read = 0.1 * in
	}
	r := func(x float64) float64 { return math.Round(x*1e6) / 1e6 }
	return Price{In: in, Out: out, Write5m: r(1.25 * in), Write1h: r(2 * in), Read: r(read), Known: true}
}

// SeedPrices are the defaults written to a missing prices file.
func SeedPrices() Prices {
	p := Prices{
		"claude-fable-5-2":  price(8, 40, 0.20),
		"claude-opus-5-5":   price(4, 20, 0.20),
		"claude-opus-5":     price(5, 25, 0),
		"claude-opus-4":     price(5, 25, 0),
		"claude-sonnet-5-5": price(2, 10, 0.10),
		"claude-sonnet-5":   price(2, 10, 0),
		"claude-sonnet-4":   price(3, 15, 0),
		"claude-haiku-5-5":  price(0.10, 0.50, 0),
		"claude-haiku-4-5":  price(1, 5, 0),
		"gpt-":              {}, // OpenAI/Codex: tokens only until filled in
	}
	for k, v := range EnginePrices() {
		p[k] = v
	}
	return p
}

// providerPrice is a price where cache writes cost the input price (DeepSeek
// and Gemini charge no separate cache write).
func providerPrice(in, out, read float64) Price {
	return Price{In: in, Out: out, Write5m: in, Write1h: in, Read: read, Known: true}
}

// EnginePrices are the entries of the engines besides Claude and Codex.
// LoadPrices adds them to a price file that lacks them (a file written
// before engines); an entry in the file wins. USD per million tokens,
// checked 2026-12-19:
//   - DeepSeek: api-docs.deepseek.com/quick_start/pricing, peak hours
//     (01-04 and 06-10 UTC on weekdays; off-peak is half), cache hit as read.
//   - Gemini: aistudio.google.com/docs/pricing, paid tier, prompts up to
//     200k tokens; gemini-3.6/3.8-flash at the price valid through
//     2026-12-31 (it doubles on 2027-01-01).
//   - OpenRouter passes the provider's price through: anthropic/ ids are
//     priced as Anthropic's, by the same table as Claude.
func EnginePrices() Prices {
	return Prices{
		"deepseek-flash":            providerPrice(0.30, 1.20, 0.006),
		"deepseek-v4-flash":         providerPrice(0.30, 1.20, 0.006),
		"deepseek-v4-pro":           providerPrice(1.32, 3.96, 0.044),
		"gemini-3.1-pro":            providerPrice(2, 12, 0.20),
		"gemini-3-flash":            providerPrice(0.50, 3, 0.05),
		"gemini-3.6-flash":          providerPrice(0.75, 3.75, 0.075),
		"gemini-3.8-flash":          providerPrice(0.75, 3.75, 0.075),
		"gemini-3.1-flash-lite":     providerPrice(0.25, 1.50, 0.025),
		"gemini-3.5-flash-lite":     providerPrice(0.30, 2.50, 0.03),
		"gemini-":                   {}, // other Gemini models: tokens only until filled in
		"anthropic/claude-opus-5":   price(5, 25, 0),
		"anthropic/claude-sonnet-5": price(2, 10, 0),
		"anthropic/claude-haiku-5":  price(0.10, 0.50, 0),
	}
}

type pricesFile struct {
	Models map[string]Price `toml:"models"`
}

// LoadPrices reads the price table at path. A missing file is created with
// SeedPrices. In an entry, omitted write/read prices default to 1.25x/2x/0.1x
// of in, and an omitted known flag means known when in or out is set.
func LoadPrices(path string) (Prices, error) {
	var pf pricesFile
	md, err := toml.DecodeFile(path, &pf)
	if errors.Is(err, fs.ErrNotExist) {
		seed := SeedPrices()
		if werr := writePrices(path, seed); werr != nil {
			return seed, werr
		}
		return seed, nil
	}
	if err != nil {
		return nil, fmt.Errorf("prices %s: %w", path, err)
	}
	out := Prices{}
	for name, p := range EnginePrices() {
		out[name] = p // added to an older file; the file's own entry wins below
	}
	for name, p := range pf.Models {
		def := func(f string) bool { return md.IsDefined("models", name, f) }
		if !def("write5m") {
			p.Write5m = 1.25 * p.In
		}
		if !def("write1h") {
			p.Write1h = 2 * p.In
		}
		if !def("read") {
			p.Read = 0.1 * p.In
		}
		if !def("known") {
			p.Known = p.In > 0 || p.Out > 0
		}
		out[name] = p
	}
	return out, nil
}

func writePrices(path string, p Prices) error {
	var b strings.Builder
	b.WriteString("# Baton price table, USD per million tokens (API-equivalent, not a bill).\n")
	b.WriteString("# Keys are model-ID prefixes; the longest matching prefix wins.\n")
	b.WriteString("# known = false means tokens are counted but no USD is shown.\n")
	for _, name := range sortedKeys(p) {
		pr := p[name]
		fmt.Fprintf(&b, "\n[models.%q]\nin = %g\nout = %g\nwrite5m = %g\nwrite1h = %g\nread = %g\nknown = %t\n",
			name, pr.In, pr.Out, pr.Write5m, pr.Write1h, pr.Read, pr.Known)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("prices dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".prices-*.toml")
	if err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write prices: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write prices: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write prices: %w", err)
	}
	return nil
}
