package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"baton/internal/orchestrator"
	"baton/internal/restrict"
	"baton/internal/settings"
	"baton/internal/state"
)

// MergeDigest (T-66) folds the autopilot's merge reports into one message per window: a burst of
// auto-merges is one summary with one Revert button per merge instead of a message each. The pending
// merges are kept in the settings table, so a restart does not lose a report (or its Revert button).
// While the chat is muted (/quiet) the summary waits and goes out when the quiet ends.
type MergeDigest struct {
	DB *state.DB
	// Window is how long the first merge of a burst waits for company (0 = DefaultMergeWindow).
	Window time.Duration
	// Announce sends the summary with its keyboard to the owner's chat (the bot's Announce).
	Announce func(ctx context.Context, text string, m *Markup) error
	// Also sends the plain summary to the other notification channels once Announce delivered it (nil = none).
	Also func(title, body string)
	// Fallback sends a plain message when Announce fails (the generic notifier, no buttons).
	Fallback func(title, body string) error
	// Lang is the owner's language; Link the Board, for merges past the buttons.
	Lang func() orchestrator.Lang
	Link string
	// Pol hides the project and item names that mention a restricted term.
	Pol restrict.Policy
	Log *slog.Logger

	mu      sync.Mutex
	retryAt time.Time
	// sending is set while a summary is out (the send runs without mu, so Add never waits for Telegram).
	sending bool
	// sent are the merges of a summary that went out but are still stored (removing them failed):
	// they are removed before anything else and never sent again. sentDropped likewise.
	sent        map[mergeKey]bool
	sentDropped int
	// saveHook, when set (tests), runs before every save and can fail it.
	saveHook func() error
}

// mergeKey identifies a queued merge.
type mergeKey struct{ review, at int64 }

// MergeEntry is one auto-merge waiting for the summary.
type MergeEntry struct {
	ReviewID int64  `json:"review_id"`
	Project  string `json:"project,omitempty"`
	Item     string `json:"item"`
	// Line is the merge without the "Autopilot merged" prefix (see MergeLine): already safe to send.
	Line string `json:"line"`
	At   int64  `json:"at"`
}

type mergeQueue struct {
	Entries []MergeEntry `json:"entries"`
	Dropped int          `json:"dropped,omitempty"`
}

const (
	// DefaultMergeWindow is the summary window when the config sets none.
	DefaultMergeWindow = 30 * time.Minute
	// MaxRevertButtons is how many Revert buttons one summary carries; the rest are reverted in the browser.
	MaxRevertButtons = 8
	maxMergeQueue    = 50
	mergeLineRunes   = 200
	mergeSummaryLine = 90  // a merge's line in a summary of several
	mergeTextRunes   = 490 // the client sends at most 500 characters
)

func (d *MergeDigest) window() time.Duration {
	if d.Window > 0 {
		return d.Window
	}
	return DefaultMergeWindow
}

func (d *MergeDigest) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

func (d *MergeDigest) lang() orchestrator.Lang {
	if d.Lang != nil {
		return d.Lang()
	}
	return orchestrator.LangEN
}

// errUnreadableQueue: the stored queue is not valid JSON.
var errUnreadableQueue = errors.New("telegram: merge queue unreadable")

func (d *MergeDigest) load() (mergeQueue, error) {
	var q mergeQueue
	v := settings.Get(d.DB, keyMergeQueue, "")
	if v == "" {
		return q, nil
	}
	if err := json.Unmarshal([]byte(v), &q); err != nil {
		return mergeQueue{}, fmt.Errorf("%w: %w", errUnreadableQueue, err)
	}
	return q, nil
}

// loadForWrite is load before a change: an unreadable queue is first kept under a backup key (never
// silently overwritten), then the change starts from an empty queue; when the backup cannot be
// written nothing is changed.
func (d *MergeDigest) loadForWrite() (mergeQueue, error) {
	q, err := d.load()
	if !errors.Is(err, errUnreadableQueue) {
		return q, err
	}
	raw := settings.Get(d.DB, keyMergeQueue, "")
	if berr := settings.Set(d.DB, keyMergeQueueUnreadable, raw); berr != nil {
		return q, fmt.Errorf("%w; keeping it, not overwritten: backup: %w", err, berr)
	}
	d.log().Warn("telegram: merge queue unreadable; kept under "+keyMergeQueueUnreadable+", starting a new one", "err", err)
	return mergeQueue{}, nil
}

func (d *MergeDigest) save(q mergeQueue) error {
	if d.saveHook != nil {
		if err := d.saveHook(); err != nil {
			return fmt.Errorf("telegram: merge queue: %w", err)
		}
	}
	b, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("telegram: merge queue: %w", err)
	}
	if err := settings.Set(d.DB, keyMergeQueue, string(b)); err != nil {
		return fmt.Errorf("telegram: merge queue: %w", err)
	}
	return nil
}

// Add queues a merge for the next summary. A full queue drops its oldest entry (counted in the text).
func (d *MergeDigest) Add(now time.Time, e MergeEntry) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	q, err := d.loadForWrite()
	if err != nil {
		return err
	}
	e.At = now.Unix()
	e.Line = clip(oneLine(e.Line), mergeLineRunes)
	q.Entries = append(q.Entries, e)
	if len(q.Entries) > maxMergeQueue {
		q.Dropped += len(q.Entries) - maxMergeQueue
		q.Entries = q.Entries[len(q.Entries)-maxMergeQueue:]
	}
	return d.save(q)
}

// removeSent takes the merges of the last summary out of the store (mu held).
func (d *MergeDigest) removeSent() error {
	if len(d.sent) == 0 && d.sentDropped == 0 {
		return nil
	}
	q, err := d.loadForWrite()
	if err != nil {
		return err
	}
	kept := q.Entries[:0:0]
	for _, e := range q.Entries {
		if !d.sent[mergeKey{e.ReviewID, e.At}] {
			kept = append(kept, e)
		}
	}
	q.Entries = kept
	q.Dropped = max(0, q.Dropped-d.sentDropped)
	if err := d.save(q); err != nil {
		return err
	}
	d.sent, d.sentDropped = nil, 0
	return nil
}

// Run sends due summaries until ctx ends.
func (d *MergeDigest) Run(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		d.Tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick sends the summary once the window since the first pending merge has passed and the chat is
// not muted. The send runs without the lock; afterwards only the merges it carried are removed, so a
// merge queued meanwhile waits for the next summary. A failed send with buttons falls back to plain
// text; when both fail, or the sent merges cannot be removed, the next try is a minute later and
// nothing is sent twice.
func (d *MergeDigest) Tick(ctx context.Context, now time.Time) {
	d.mu.Lock()
	if d.sending || now.Before(d.retryAt) {
		d.mu.Unlock()
		return
	}
	if err := d.removeSent(); err != nil {
		d.log().Warn("telegram: merge queue: sent merges not removed", "err", err)
		d.retryAt = now.Add(time.Minute)
		d.mu.Unlock()
		return
	}
	q, err := d.loadForWrite()
	if err != nil {
		d.log().Warn("telegram: merge queue", "err", err)
		d.retryAt = now.Add(time.Minute)
		d.mu.Unlock()
		return
	}
	if len(q.Entries) == 0 || Quieted(d.DB, now) || now.Sub(time.Unix(q.Entries[0].At, 0)) < d.window() {
		d.mu.Unlock()
		return
	}
	d.sending = true
	d.mu.Unlock()

	ok := d.send(ctx, q)

	d.mu.Lock()
	defer d.mu.Unlock()
	d.sending = false
	if !ok {
		d.retryAt = now.Add(time.Minute)
		return
	}
	d.sent = make(map[mergeKey]bool, len(q.Entries))
	for _, e := range q.Entries {
		d.sent[mergeKey{e.ReviewID, e.At}] = true
	}
	d.sentDropped = q.Dropped
	if err := d.removeSent(); err != nil {
		d.log().Warn("telegram: merge queue: sent merges not removed, retrying", "err", err)
		d.retryAt = now.Add(time.Minute)
	}
}

// send delivers one summary (no lock held): with buttons, else as plain text.
func (d *MergeDigest) send(ctx context.Context, q mergeQueue) bool {
	l := d.lang()
	text, kb := composeMerges(d.Pol, q, l, d.Link)
	err := errNoAnnounce
	if d.Announce != nil {
		err = d.Announce(ctx, text, kb)
	}
	if err == nil {
		if d.Also != nil {
			d.Also("Baton", plainMerges(d.Pol, q, l, d.Link))
		}
		return true
	}
	d.log().Warn("telegram: merge summary with buttons not sent", "err", clip(oneLine(err.Error()), 200))
	if d.Fallback == nil {
		return false
	}
	if ferr := d.Fallback("Baton", plainMerges(d.Pol, q, l, d.Link)); ferr != nil {
		d.log().Warn("telegram: merge summary not sent", "err", clip(oneLine(ferr.Error()), 200))
		return false
	}
	return true
}

var errNoAnnounce = errors.New("telegram: no chat to announce in")

// composeMerges is the summary text and its keyboard: one merge keeps the old shape (one line, one
// Revert button); several are listed under a header, with a Revert button each up to
// MaxRevertButtons and a pointer to the browser for the rest. The text fits the client's 500
// characters: the pointer is reserved first, and lines that do not fit are counted instead.
func composeMerges(pol restrict.Policy, q mergeQueue, l orchestrator.Lang, link string) (string, *Markup) {
	kb := &Markup{}
	for i, e := range q.Entries {
		if i >= MaxRevertButtons {
			break
		}
		label := strings.TrimSpace(l.Tr("Revert ", "Vrátit ") + mergeName(pol, e))
		kb.Rows = append(kb.Rows, []Button{{Text: clip(oneLine(label), 40), Data: cbData(actRevert, e.ReviewID, "")}})
	}
	if len(q.Entries) == 1 && q.Dropped == 0 {
		return l.Tr("Autopilot merged ", "Autopilot sloučil ") + q.Entries[0].Line, RevertButton(q.Entries[0].ReviewID, l)
	}
	var tail strings.Builder
	if q.Dropped > 0 {
		fmt.Fprintf(&tail, l.Tr("\n(%d older merges only in the browser)", "\n(%d starších sloučení jen v prohlížeči)"), q.Dropped)
	}
	if rest := len(q.Entries) - MaxRevertButtons; rest > 0 {
		fmt.Fprintf(&tail, l.Tr("\n+%d more without a button: revert them in the browser", "\n+%d dalších bez tlačítka: vrátíš je v prohlížeči"), rest)
		if link != "" {
			tail.WriteString(" " + link)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, l.Tr("Autopilot merged %d tasks:", "Autopilot sloučil %d úkolů:"), len(q.Entries)+q.Dropped)
	budget := mergeTextRunes - runes(tail.String()) - 24 // room for "and N more"
	for i, e := range q.Entries {
		line := "\n- " + clip(e.Line, mergeSummaryLine)
		if runes(b.String())+runes(line) > budget {
			fmt.Fprintf(&b, l.Tr("\n- and %d more", "\n- a dalších %d"), len(q.Entries)-i)
			break
		}
		b.WriteString(line)
	}
	return b.String() + tail.String(), kb
}

func runes(s string) int { return len([]rune(s)) }

// plainMerges is the summary for the generic notifier (no buttons, at most 500 characters there).
func plainMerges(pol restrict.Policy, q mergeQueue, l orchestrator.Lang, link string) string {
	var b strings.Builder
	fmt.Fprintf(&b, l.Tr("Autopilot merged %d task(s):", "Autopilot sloučil úkolů: %d:"), len(q.Entries)+q.Dropped)
	for _, e := range q.Entries {
		b.WriteString(" " + mergeName(pol, e) + ";")
	}
	b.WriteString(l.Tr(" Revert in the browser.", " Vrátit lze v prohlížeči."))
	text := clip(oneLine(b.String()), 420)
	if link != "" {
		text += " " + link
	}
	return text
}

// mergeName is "<item> <project>" for a button or a plain line; a part that mentions a restricted
// term is left out (the line itself was made safe by MergeLine, the raw names were not).
func mergeName(pol restrict.Policy, e MergeEntry) string {
	var parts []string
	for _, p := range []struct {
		s string
		n int
	}{{e.Item, 12}, {e.Project, 24}} {
		if t := safeTitle(pol, p.s, p.n); t != "(hidden)" && t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}
