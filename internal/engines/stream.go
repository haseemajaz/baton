package engines

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Bounds of what Baton keeps of an agent's output while it runs: the output
// is parsed line by line as it arrives (lines up to maxLine) and only a tail
// (maxTail) is kept for error detection; agent.log has it all.
const (
	maxLine = 16 << 20
	maxTail = 8 << 20
)

// ErrCostCap wraps the error of a run the cost watchdog stopped.
var ErrCostCap = errors.New("spend cap reached")

// lineFeed is an io.Writer that hands each complete line to fn as it
// arrives. A line longer than maxLine is skipped and recorded in err; the
// last maxTail bytes are kept in tail. Write never fails (it shares a
// MultiWriter with the run's log). Not safe for concurrent Writes; the
// output copier is the only writer.
type lineFeed struct {
	fn       func(line []byte)
	buf      []byte
	skipping bool
	err      error
	tail     tailBuf
}

func (f *lineFeed) Write(p []byte) (int, error) {
	n := len(p)
	f.tail.write(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !f.skipping {
			if len(f.buf)+len(chunk) > maxLine {
				f.skipping, f.buf = true, f.buf[:0]
				if f.err == nil {
					f.err = fmt.Errorf("an output line over %d MiB was skipped", maxLine>>20)
				}
			} else {
				f.buf = append(f.buf, chunk...)
			}
		}
		if i < 0 {
			break
		}
		if !f.skipping {
			f.fn(f.buf)
		}
		f.buf, f.skipping = f.buf[:0], false
		p = p[i+1:]
	}
	return n, nil
}

// close hands over a last line without a newline.
func (f *lineFeed) close() {
	if len(f.buf) > 0 && !f.skipping {
		f.fn(f.buf)
	}
	f.buf = nil
}

// tailBuf keeps the last maxTail bytes written.
type tailBuf struct{ b []byte }

func (t *tailBuf) write(p []byte) {
	if len(p) >= maxTail {
		t.b = append(t.b[:0], p[len(p)-maxTail:]...)
		return
	}
	t.b = append(t.b, p...)
	if len(t.b) > 2*maxTail {
		t.b = append(t.b[:0], t.b[len(t.b)-maxTail:]...)
	}
}

func (t *tailBuf) bytes() []byte {
	if len(t.b) > maxTail {
		return t.b[len(t.b)-maxTail:]
	}
	return t.b
}

// jsonLine trims a stream line to its JSON object: terminal escapes before
// it (a pseudo-terminal) and a CR after it go; nil when it is no object.
func jsonLine(line []byte) []byte {
	line = bytes.TrimSpace(bytes.TrimRight(line, "\r"))
	if i := bytes.IndexByte(line, '{'); i > 0 {
		line = line[i:]
	}
	if len(line) == 0 || line[0] != '{' {
		return nil
	}
	return line
}

// boundedText keeps the last maxSummary bytes of text appended to it.
type boundedText struct{ strings.Builder }

const maxSummary = 1 << 20

func (b *boundedText) add(s string) {
	if b.Len()+len(s) > 2*maxSummary {
		keep := b.String()
		if len(keep) > maxSummary {
			keep = keep[len(keep)-maxSummary:]
		}
		b.Reset()
		b.WriteString(keep)
	}
	b.WriteString(s)
}

// Price is what a model costs, USD per million tokens (Baton's price table).
type Price struct {
	In         float64 `json:"in"`
	Out        float64 `json:"out"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Cost prices u.
func (p Price) Cost(u Usage) float64 {
	return (float64(u.Input)*p.In + float64(u.Output)*p.Out + float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite) / 1e6
}

// meter is the cost watchdog: it prices the usage a run streams (the
// engine's own cost when that is higher) and stops the run when it reaches
// the spec's cap. nil when the run has no cap or nothing to price with.
type meter struct {
	cap   float64
	price *Price
	stop  func(error)
	mu    sync.Mutex
	fired bool
	usd   float64
}

// newMeter returns the watchdog of s, or nil without a cap.
func newMeter(s RunSpec, stop func(error)) *meter {
	if s.CapUSD <= 0 {
		return nil
	}
	return &meter{cap: s.CapUSD, price: s.Price, stop: stop}
}

// observe takes the run's usage so far (cumulative).
func (m *meter) observe(u *Usage) {
	if m == nil || u == nil {
		return
	}
	usd := max(u.CostUSD, 0)
	if m.price != nil {
		usd = max(usd, m.price.Cost(*u))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usd = max(m.usd, usd)
	if m.usd >= m.cap && !m.fired {
		m.fired = true
		m.stop(fmt.Errorf("%w: $%.2f of $%.2f (Baton's price table and the engine's reported cost)", ErrCostCap, m.usd, m.cap))
	}
}

// scrubWriter replaces secret values in what it passes on. It holds back
// at most a partial secret at the end of a write (and a line up to 64 KiB),
// so a secret split across writes is still caught; flush at the end.
// Safe for concurrent use (stdout and stderr share it).
type scrubWriter struct {
	mu   sync.Mutex
	w    io.Writer
	re   *regexp.Regexp
	keep int
	buf  []byte
}

// newScrubWriter returns w itself when there is nothing to scrub.
func newScrubWriter(w io.Writer, secrets []string) io.Writer {
	var quoted []string
	keep := 0
	for _, s := range secrets {
		if len(s) >= 6 {
			quoted = append(quoted, regexp.QuoteMeta(s))
			keep = max(keep, len(s)-1)
		}
	}
	if len(quoted) == 0 {
		return w
	}
	return &scrubWriter{w: w, re: regexp.MustCompile(strings.Join(quoted, "|")), keep: keep}
}

func (s *scrubWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	s.buf = s.re.ReplaceAll(s.buf, []byte("***"))
	cut := bytes.LastIndexByte(s.buf, '\n') + 1
	if len(s.buf)-cut > 64<<10 || cut == 0 && len(s.buf) > s.keep {
		cut = max(cut, len(s.buf)-s.keep)
	}
	if cut > 0 {
		if _, err := s.w.Write(s.buf[:cut]); err != nil {
			return 0, err
		}
		s.buf = append(s.buf[:0], s.buf[cut:]...)
	}
	return len(p), nil
}

// flush writes what is held back.
func (s *scrubWriter) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) > 0 {
		_, _ = s.w.Write(s.re.ReplaceAll(s.buf, []byte("***")))
		s.buf = nil
	}
}

// scrubText replaces secret values (6 bytes or longer) in t.
func scrubText(t string, secrets []string) string {
	for _, s := range secrets {
		if len(s) >= 6 {
			t = strings.ReplaceAll(t, s, "***")
		}
	}
	return t
}

// streamRun runs the agent, feeding its stdout to line as it arrives;
// usage returns the run's cumulative usage so far for the cost watchdog,
// which stops the run (its process group; the runner then kills its
// cgroup) at the spec's cap. It returns the output's tail and, apart from
// the run's error, a problem reading the output (a skipped line).
func streamRun(ctx context.Context, s RunSpec, bin string, args []string, o procOpts, line func([]byte), usage func() *Usage) (tail []byte, readErr, err error) {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	m := newMeter(s, stop)
	feed := &lineFeed{fn: func(b []byte) {
		line(b)
		m.observe(usage())
	}}
	err = runProc(ctx, s, bin, args, feed, o)
	feed.close()
	if cause := context.Cause(ctx); errors.Is(cause, ErrCostCap) {
		err = fmt.Errorf("%s: %w", bin, cause)
	}
	return feed.tail.bytes(), feed.err, err
}

// finishText scrubs the run's credentials from a summary and writes it to
// LogDir/summary.md.
func finishText(s RunSpec, out *Result) {
	secrets := ProfileSecrets(s.Env)
	out.Summary = scrubText(out.Summary, secrets)
	for i, d := range out.Denials {
		out.Denials[i] = scrubText(d, secrets)
	}
	if s.LogDir != "" && out.Summary != "" {
		_ = os.WriteFile(filepath.Join(s.LogDir, "summary.md"), []byte(out.Summary+"\n"), 0o600)
	}
}
