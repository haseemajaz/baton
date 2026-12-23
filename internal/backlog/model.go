// Package backlog parses, edits and stores a repo's BACKLOG.md.
//
// The format is plain Markdown (spec section 5.2). Everything the parser does
// not understand is kept byte-for-byte; only items changed by an operation are
// re-rendered.
package backlog

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Status is the section an item lives in. The order is the fixed section order.
type Status int

// Statuses in their fixed section order.
const (
	NeedsDecision Status = iota
	Ready
	InProgress
	InReview
	Blocked
	Done
)

// AllStatuses lists every status in section order.
var AllStatuses = []Status{NeedsDecision, Ready, InProgress, InReview, Blocked, Done}

var statusTitles = [...]string{"Needs decision", "Ready", "In progress", "In review", "Blocked", "Done"}

// Title is the section heading text of s.
func (s Status) Title() string {
	if s < NeedsDecision || s > Done {
		return "Unknown"
	}
	return statusTitles[s]
}

// String implements fmt.Stringer.
func (s Status) String() string { return s.Title() }

// ParseStatus maps a section heading text (case-insensitive, surrounding
// space ignored) to a Status.
func ParseStatus(title string) (Status, bool) {
	title = strings.TrimSpace(title)
	for i, t := range statusTitles {
		if strings.EqualFold(t, title) {
			return Status(i), true
		}
	}
	return 0, false
}

// Kind is the ID prefix: 'D' (decision) or 'T' (task or bug).
type Kind byte

// Item kinds.
const (
	KindDecision Kind = 'D'
	KindTask     Kind = 'T'
)

// Note is a `Key: text` annotation, either inline on the item line or a body line.
type Note struct {
	Key, Text string
}

// Note keys. Inline keys render on the item line, the others as body lines.
const (
	KeyDecision       = "Decision"
	KeyEvidence       = "Evidence"
	KeyBlocked        = "Blocked"
	KeyBranch         = "Branch"
	KeyDiff           = "Diff"
	KeyContext        = "Context"
	KeyOptions        = "Options"
	KeyRecommendation = "Recommendation"
	KeyRun            = "Run"      // dispatcher run id (stage 2)
	KeyFeedback       = "Feedback" // the owner's send-back feedback for the next run
	KeyStartAt        = "Start-at" // the dispatcher does not start the item before this time (T-79)
)

// TagHeld marks a task the dispatcher must not start on its own: it was filed from Telegram, and
// only the owner pressing Run in the browser makes work run. RunNow ignores it.
const TagHeld = "held"

// TagNeedsOwner marks a task that needs a change the autopilot never makes on its own (a path its
// deny globs cover, or more than its size limits): it is filed held and is never auto-merged.
const TagNeedsOwner = "needs-owner"

// IsNeedsTag reports whether tag is a "needs-<something>" tag, in any case: #needs-owner, or the older
// #needs-<handle> of a backlog written under another owner handle. Any of them means "this needs a
// person", whatever handle is configured, so none is ever merged or started without the owner.
func IsNeedsTag(tag string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(tag)), "needs-")
}

// NoteKeys lists all known note keys.
var NoteKeys = []string{KeyDecision, KeyEvidence, KeyBlocked, KeyBranch, KeyDiff, KeyContext, KeyOptions, KeyRecommendation, KeyRun, KeyFeedback, KeyStartAt}

var inlineKeys = []string{KeyEvidence, KeyDecision, KeyBlocked, KeyBranch}

// IsNoteKey reports whether key is a known note key (exact case).
func IsNoteKey(key string) bool { return slices.Contains(NoteKeys, key) }

func isInlineKey(key string) bool { return slices.Contains(inlineKeys, key) }

// Item is one backlog entry.
type Item struct {
	ID       string // e.g. "T-12"
	Kind     Kind
	Num      int
	Title    string
	Checked  bool
	Priority int      // 1..3, 0 = none
	Tags     []string // without '#'
	Owner    string   // "agent", a person's handle (e.g. "owner"), or ""
	Size     string   // "s" | "m" | "l" | ""
	FP       string   // audit fingerprint, hex
	Notes    []Note
	Body     []string // raw body lines that are not notes, with the 2-space indent removed
	Status   Status
}

func (it *Item) clone() *Item {
	c := *it
	c.Tags = slices.Clone(it.Tags)
	c.Notes = slices.Clone(it.Notes)
	c.Body = slices.Clone(it.Body)
	return &c
}

// sameContent compares everything that is rendered on the item's lines
// (Status is the section, not part of the lines).
func sameContent(a, b *Item) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Num == b.Num && a.Title == b.Title &&
		a.Checked == b.Checked && a.Priority == b.Priority && slices.Equal(a.Tags, b.Tags) &&
		a.Owner == b.Owner && a.Size == b.Size && a.FP == b.FP &&
		slices.Equal(a.Notes, b.Notes) && slices.Equal(a.Body, b.Body)
}

// sameBody compares what is rendered as body lines: non-inline notes and Body.
func sameBody(a, b *Item) bool {
	return slices.Equal(bodyNotes(a), bodyNotes(b)) && slices.Equal(a.Body, b.Body)
}

func bodyNotes(it *Item) []Note {
	var out []Note
	for _, n := range it.Notes {
		if !isInlineKey(n.Key) {
			out = append(out, n)
		}
	}
	return out
}

var (
	itemRe = regexp.MustCompile(`^- \[([ xX])\] ([DT])-(\d+)((?: .*)?)$`)
	prioRe = regexp.MustCompile(`^p[1-3]$`)
	// ownerRe: @agent, or any other @handle, which marks an item for a
	// person; the handle is kept as written.
	ownerRe = regexp.MustCompile(`^@[a-z][a-z0-9_-]{0,31}$`)
	sizeRe  = regexp.MustCompile(`^size:[sml]$`)
	fpRe    = regexp.MustCompile(`^fp:[0-9a-f]+$`)
)

// OwnerAgent marks an item for the dispatcher's agents.
const OwnerAgent = "agent"

// OwnerWord is what a person or an agent may write for "the human owner";
// it becomes the configured handle (config owner_handle).
const OwnerWord = "owner"

// NormalizeOwner maps an owner given to a write (CLI, MCP, UI) to the
// handle written into BACKLOG.md: "" (none), "agent", or handle, the
// configured owner handle, for "owner" or the handle itself. A leading @ and
// case are ignored; anything else is refused.
func NormalizeOwner(in, handle string) (string, error) {
	o := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(in), "@"))
	switch o {
	case "", OwnerAgent:
		return o, nil
	case OwnerWord, handle:
		return handle, nil
	}
	return "", fmt.Errorf("owner %q unknown: use agent or owner, or omit it", in)
}

// applyToken sets the field for a trailing title token and reports whether
// word was a token.
func applyToken(it *Item, word string) bool {
	switch {
	case prioRe.MatchString(word):
		if it.Priority == 0 {
			it.Priority = int(word[1] - '0')
		}
	case strings.HasPrefix(word, "#") && len(word) > 1:
		it.Tags = append(it.Tags, word[1:])
	case ownerRe.MatchString(word):
		if it.Owner == "" {
			it.Owner = word[1:]
		}
	case sizeRe.MatchString(word):
		if it.Size == "" {
			it.Size = word[len("size:"):]
		}
	case fpRe.MatchString(word):
		if it.FP == "" {
			it.FP = word[len("fp:"):]
		}
	default:
		return false
	}
	return true
}

// parseItemRest fills Title, tokens and inline notes from the text after the ID.
func parseItemRest(it *Item, rest string) {
	type hit struct {
		pos int
		key string
	}
	var hits []hit
	for _, k := range NoteKeys {
		pat := "  " + k + ":"
		for off := 0; ; {
			i := strings.Index(rest[off:], pat)
			if i < 0 {
				break
			}
			hits = append(hits, hit{off + i, k})
			off += i + len(pat)
		}
	}
	slices.SortFunc(hits, func(a, b hit) int { return a.pos - b.pos })
	titlePart := rest
	if len(hits) > 0 {
		titlePart = rest[:hits[0].pos]
		for i, h := range hits {
			end := len(rest)
			if i+1 < len(hits) {
				end = hits[i+1].pos
			}
			start := h.pos + 2 + len(h.key) + 1
			if start > end { // overlapping matches cannot happen, but stay safe
				continue
			}
			it.Notes = append(it.Notes, Note{Key: h.key, Text: strings.TrimSpace(rest[start:end])})
		}
	}
	s := strings.TrimSpace(titlePart)
	for s != "" {
		i := strings.LastIndexAny(s, " \t")
		word := s[i+1:]
		if !applyToken(it, word) {
			break
		}
		s = strings.TrimRight(s[:max(i, 0)], " \t")
	}
	slices.Reverse(it.Tags)
	it.Title = s
}

// parseBodyLine strips the indent and either returns a note or the raw line.
func parseBodyLine(text string) (Note, string, bool) {
	raw := text
	switch {
	case strings.HasPrefix(raw, "  "):
		raw = raw[2:]
	case strings.HasPrefix(raw, "\t"):
		raw = raw[1:]
	}
	t := strings.TrimSpace(raw)
	if k, v, ok := strings.Cut(t, ":"); ok && IsNoteKey(k) {
		return Note{Key: k, Text: strings.TrimSpace(v)}, "", true
	}
	return Note{}, raw, false
}

var newlines = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// clean makes s safe for a single rendered line.
func clean(s string) string { return strings.TrimSpace(newlines.Replace(s)) }

// render produces the item's lines (without line endings).
func (it *Item) render() []string {
	var b strings.Builder
	b.WriteString("- [")
	if it.Checked {
		b.WriteByte('x')
	} else {
		b.WriteByte(' ')
	}
	b.WriteString("] ")
	b.WriteString(it.ID)
	add := func(s string) {
		if s != "" {
			b.WriteByte(' ')
			b.WriteString(s)
		}
	}
	add(clean(it.Title))
	if it.Priority >= 1 && it.Priority <= 3 {
		add("p" + string(rune('0'+it.Priority)))
	}
	for _, t := range it.Tags {
		t = strings.TrimPrefix(clean(t), "#")
		if t != "" {
			add("#" + strings.ReplaceAll(t, " ", "-"))
		}
	}
	if it.Owner != "" {
		add("@" + strings.TrimPrefix(clean(it.Owner), "@"))
	}
	if it.Size != "" {
		add("size:" + clean(it.Size))
	}
	if it.FP != "" {
		add("fp:" + clean(it.FP))
	}
	var body []string
	for _, n := range it.Notes {
		if isInlineKey(n.Key) {
			b.WriteString("  " + n.Key + ": " + clean(n.Text))
		}
	}
	lines := []string{b.String()}
	for _, n := range it.Notes {
		if !isInlineKey(n.Key) {
			body = append(body, "  "+n.Key+": "+clean(n.Text))
		}
	}
	// Blank Body entries render as empty lines; leading and trailing ones are
	// dropped because they would not parse back as part of the item.
	text := slices.Clone(it.Body)
	for len(text) > 0 && strings.TrimSpace(text[0]) == "" {
		text = text[1:]
	}
	for len(text) > 0 && strings.TrimSpace(text[len(text)-1]) == "" {
		text = text[:len(text)-1]
	}
	for _, l := range text {
		l = strings.TrimRight(newlines.Replace(l), " \t")
		if strings.TrimSpace(l) == "" {
			body = append(body, "")
			continue
		}
		body = append(body, "  "+l)
	}
	return append(lines, body...)
}
