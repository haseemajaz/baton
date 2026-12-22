package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"baton/internal/planlimits"

	"github.com/klauspost/compress/zstd"
)

var (
	markSessionMeta = []byte(`"session_meta"`)
	markTurnContext = []byte(`"turn_context"`)
	markTokenCount  = []byte(`"token_count"`)
)

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Ordinal   *int64          `json:"ordinal"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexMeta struct {
	ID  string `json:"id"`
	CWD string `json:"cwd"`
}

type codexTurn struct {
	Model string `json:"model"`
	CWD   string `json:"cwd"`
}

// codexTokens is a token_count usage block. Comparable, so repeated totals
// can be detected with ==.
type codexTokens struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
}

func (a codexTokens) minus(b codexTokens) codexTokens {
	return codexTokens{
		InputTokens:           max(a.InputTokens-b.InputTokens, 0),
		CachedInputTokens:     max(a.CachedInputTokens-b.CachedInputTokens, 0),
		CacheWriteInputTokens: max(a.CacheWriteInputTokens-b.CacheWriteInputTokens, 0),
		OutputTokens:          max(a.OutputTokens-b.OutputTokens, 0),
	}
}

type codexEvent struct {
	Type       string          `json:"type"`
	RateLimits json.RawMessage `json:"rate_limits"`
	Info       *struct {
		Total *codexTokens `json:"total_token_usage"`
		Last  *codexTokens `json:"last_token_usage"`
	} `json:"info"`
}

// ParseCodex parses one Codex rollout (plain JSONL). Undecodable lines,
// including a truncated last line, are skipped. On a read error the records
// parsed so far are returned with the error.
//
// Codex re-emits token_count (for example on rate-limit updates) with an
// unchanged total_token_usage; such repeats are not new usage and are
// skipped. An event without last_token_usage is costed as the growth of
// total_token_usage since the previous event.
func ParseCodex(r io.Reader) ([]Record, error) {
	p, err := parseCodex(r)
	return p.recs, err
}

// codexParse is what one rollout yields: its usage records, the message keys
// of skipped repeated token_count events (rows stored for them earlier are
// removed) and the latest plan-limit reading (nil when none).
type codexParse struct {
	recs    []Record
	skipped []string
	limits  *planlimits.Reading
}

// parseCodex is ParseCodex that also returns the message keys of skipped
// repeated token_count events and the latest rate_limits reading.
func parseCodex(r io.Reader) (codexParse, error) {
	var (
		limits         *planlimits.Reading
		out            []Record
		skipped        []string
		session, cwd   string
		model          string
		lineNo         int64
		pendingNoModel []int
		prevTotal      *codexTokens
	)
	err := eachLine(bufio.NewReaderSize(r, 1<<20), func(line []byte) {
		lineNo++
		isMeta := bytes.Contains(line, markSessionMeta)
		isTurn := bytes.Contains(line, markTurnContext)
		isTok := bytes.Contains(line, markTokenCount)
		if !isMeta && !isTurn && !isTok {
			return
		}
		var l codexLine
		if json.Unmarshal(line, &l) != nil {
			return
		}
		switch l.Type {
		case "session_meta":
			var m codexMeta
			if json.Unmarshal(l.Payload, &m) == nil {
				if m.ID != "" {
					session = m.ID
				}
				if m.CWD != "" {
					cwd = m.CWD
				}
			}
		case "turn_context":
			var t codexTurn
			if json.Unmarshal(l.Payload, &t) == nil {
				if t.Model != "" {
					model = t.Model
					for _, i := range pendingNoModel {
						out[i].Model = model
					}
					pendingNoModel = nil
				}
				if t.CWD != "" {
					cwd = t.CWD
				}
			}
		case "event_msg":
			var e codexEvent
			if json.Unmarshal(l.Payload, &e) != nil || e.Type != "token_count" {
				return
			}
			// Rate limits come with every token_count, also the repeated ones
			// and those without usage; the latest one wins.
			if rl, ok := planlimits.ParseCodex(e.RateLimits, parseTS(l.Timestamp)); ok && (limits == nil || rl.At >= limits.At) {
				limits = &rl
			}
			if e.Info == nil {
				return
			}
			ord := lineNo
			if l.Ordinal != nil {
				ord = *l.Ordinal
			}
			total, last := e.Info.Total, e.Info.Last
			if total != nil && prevTotal != nil && *total == *prevTotal {
				skipped = append(skipped, strconv.FormatInt(ord, 10))
				return
			}
			if last == nil {
				if total == nil {
					return
				}
				var prev codexTokens
				if prevTotal != nil {
					prev = *prevTotal
				}
				d := total.minus(prev)
				last = &d
			}
			if total != nil {
				prevTotal = total
			}
			in := max(last.InputTokens-last.CachedInputTokens, 0)
			if model == "" {
				pendingNoModel = append(pendingNoModel, len(out))
			}
			out = append(out, Record{
				Tool: ToolCodex, Session: session, MsgKey: strconv.FormatInt(ord, 10),
				CWD: cwd, Model: model, TS: parseTS(l.Timestamp),
				Input: in, Output: last.OutputTokens, CacheRead: last.CachedInputTokens,
				CacheWrite1h: last.CacheWriteInputTokens,
			})
		}
	})
	// The session id is only known once session_meta was read; keys need it.
	for i := range out {
		if out[i].Session == "" {
			out[i].Session = session
		}
		out[i].MsgKey = out[i].Session + ":" + out[i].MsgKey
	}
	for i := range skipped {
		skipped[i] = session + ":" + skipped[i]
	}
	return codexParse{recs: out, skipped: skipped, limits: limits}, err
}

// parseCodexFile opens path (zstd-decoding *.zst) and parses it. Records
// without a session id get one derived from the file name. It also returns
// the keys of skipped repeated token_count events.
func parseCodexFile(path string) (codexParse, error) {
	f, _, err := openLog(path)
	if err != nil {
		return codexParse{}, err
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return codexParse{}, fmt.Errorf("zstd %s: %w", path, err)
		}
		defer dec.Close()
		r = dec
	}
	p, err := parseCodex(r)
	recs, skipped := p.recs, p.skipped
	noSession := (len(recs) > 0 && recs[0].Session == "") || (len(skipped) > 0 && strings.HasPrefix(skipped[0], ":"))
	if noSession {
		fallback := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".zst"), ".jsonl")
		for i := range recs {
			recs[i].Session = fallback
			recs[i].MsgKey = fallback + recs[i].MsgKey // MsgKey was ":<ordinal>"
		}
		for i := range skipped {
			skipped[i] = fallback + skipped[i]
		}
	}
	p.recs, p.skipped = recs, skipped
	if err != nil {
		return p, fmt.Errorf("read %s: %w", path, err)
	}
	return p, nil
}

// eachLine calls fn for every newline-terminated line of r and for a final
// unterminated line. Lines of any length are supported.
func eachLine(br *bufio.Reader, fn func(line []byte)) error {
	for {
		line, err := readLine(br)
		if len(line) > 0 {
			fn(line)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readLine returns the next line including its trailing '\n' (absent only
// at EOF). The returned slice is valid until the next call.
func readLine(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, err
	}
	buf := append([]byte(nil), line...)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = br.ReadSlice('\n')
		buf = append(buf, line...)
	}
	return buf, err
}
