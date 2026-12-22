package gitsync

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"baton/internal/backlog"
)

// ConflictKey starts the body line MergeBacklog adds to an item that both
// sides changed: `Conflict: <their item line> (<their section>)`.
const ConflictKey = "Conflict"

// ErrBacklogMerge means the three versions cannot be merged per item (for
// example an ID appears twice); the caller must not guess.
var ErrBacklogMerge = errors.New("gitsync: backlog cannot be merged per item")

// keptChanged is the Conflict note of an item deleted on one side and changed
// on the other.
const keptChanged = "deleted on one side, changed on the other; kept the changed version"

// MergeBacklog merges two versions of a BACKLOG.md that share base, item by
// item (keyed by ID):
//   - an item that only one side changed (content or section) takes that
//     side's version;
//   - an item both sides changed differently keeps ours (the server's) and
//     gets the body line `Conflict: <their line> (<their section>)`; its ID is
//     returned in conflicts;
//   - items added on either side are kept; the same ID added differently on
//     both sides keeps ours under that ID and adds theirs under the next
//     free number with the body line `Conflict: renumbered from <ID>` (the
//     new ID is returned in conflicts);
//   - an item deleted on one side and unchanged on the other is deleted; one
//     deleted on one side but changed on the other is kept (a conflict).
//
// Text outside items comes from ours byte for byte. Unchanged items keep
// their bytes; changed ones are re-rendered by the backlog package.
func MergeBacklog(base, ours, theirs []byte) (merged []byte, conflicts []string, err error) {
	b, err := indexItems(base)
	if err != nil {
		return nil, nil, fmt.Errorf("base: %w", err)
	}
	o, err := indexItems(ours)
	if err != nil {
		return nil, nil, fmt.Errorf("ours: %w", err)
	}
	t, err := indexItems(theirs)
	if err != nil {
		return nil, nil, fmt.Errorf("theirs: %w", err)
	}

	var (
		drop     = map[string]bool{} // in ours, must go
		replace  []string            // in ours, take theirs
		add      []string            // not in ours, take theirs
		renumber []string            // added by both differently: theirs gets a new number
		conflict []string            // keep ours, record theirs
		note     = map[string]string{}
	)
	for _, id := range t.order {
		ti, bi, oi := t.items[id], b.items[id], o.items[id]
		switch {
		case oi != nil && sameItem(oi, ti):
		case oi != nil && bi != nil && sameItem(oi, bi):
			replace = append(replace, id) // only theirs changed
		case oi != nil && bi != nil && sameItem(ti, bi):
			// only ours changed
		case oi != nil && bi == nil:
			renumber = append(renumber, id) // both added this ID, differently
		case oi != nil:
			conflict = append(conflict, id) // both changed or both added
			note[id] = itemLine(theirs, id) + " (" + ti.Status.Title() + ")"
		case bi == nil:
			add = append(add, id) // added by theirs
		case !sameItem(ti, bi):
			add = append(add, id) // ours deleted it, theirs changed it
			conflict = append(conflict, id)
			note[id] = keptChanged
		}
	}
	for _, id := range o.order {
		oi, bi := o.items[id], b.items[id]
		if t.items[id] != nil || bi == nil {
			continue // in both, or added by ours
		}
		if sameItem(oi, bi) {
			drop[id] = true // theirs deleted it, ours did not change it
			continue
		}
		conflict = append(conflict, id) // theirs deleted it, ours changed it
		note[id] = keptChanged
	}

	doc, _ := backlog.Parse(removeItems(ours, drop))
	for _, id := range replace {
		it, ti := doc.Find(id), t.items[id]
		cp := cloneItem(ti)
		cp.ID, cp.Status = it.ID, it.Status
		*it = cp
		if ti.Status != it.Status {
			if err := doc.Move(id, ti.Status); err != nil {
				return nil, nil, fmt.Errorf("%w: %w", ErrBacklogMerge, err)
			}
		}
		it.Checked = ti.Checked
	}
	for _, id := range add {
		ti := t.items[id]
		cp := cloneItem(ti)
		n := doc.Add(cp)
		n.ID, n.Kind, n.Num, n.Checked = ti.ID, ti.Kind, ti.Num, ti.Checked
	}
	for _, id := range renumber {
		ti := t.items[id]
		n := doc.Add(cloneItem(ti)) // next free number, after every other add
		n.Checked = ti.Checked
		n.Body = append(n.Body, ConflictKey+": renumbered from "+id)
		conflict = append(conflict, n.ID)
	}
	for _, id := range conflict {
		it := doc.Find(id)
		line := ConflictKey + ": " + note[id]
		if it != nil && !slices.Contains(it.Body, line) {
			it.Body = append(slices.Clone(it.Body), line)
		}
	}
	merged = doc.Bytes()

	// Guard: every expected item is there exactly once.
	got, err := indexItems(merged)
	if err != nil {
		return nil, nil, fmt.Errorf("merged: %w", err)
	}
	want := 0
	for id := range o.items {
		if !drop[id] {
			want++
		}
	}
	if len(got.items) != want+len(add)+len(renumber) {
		return nil, nil, fmt.Errorf("%w: merged %d items, want %d", ErrBacklogMerge, len(got.items), want+len(add)+len(renumber))
	}
	slices.Sort(conflict)
	return merged, conflict, nil
}

// droppedText reports whether theirs changed the text outside the items
// (headings, free text) in a way MergeBacklog does not carry over: the
// merge keeps ours' text byte for byte.
func droppedText(base, ours, theirs []byte) bool {
	t := outsideItems(theirs)
	return t != outsideItems(base) && t != outsideItems(ours)
}

// outsideItems is src without its items (item lines and bodies).
func outsideItems(src []byte) string {
	lines := splitSrc(src)
	skip := map[int]bool{}
	for _, sp := range itemSpans(lines) {
		for i := sp.start; i < sp.end; i++ {
			skip[i] = true
		}
	}
	var b strings.Builder
	for i, l := range lines {
		if !skip[i] && strings.TrimSpace(l.text) != "" {
			b.WriteString(strings.TrimRight(l.text, " \t") + "\n")
		}
	}
	return b.String()
}

// itemIndex maps canonical item IDs ("T-7") to items, in document order.
type itemIndex struct {
	items map[string]*backlog.Item
	order []string
}

func indexItems(src []byte) (itemIndex, error) {
	idx := itemIndex{items: map[string]*backlog.Item{}}
	if len(src) == 0 {
		return idx, nil
	}
	doc, _ := backlog.Parse(src)
	for _, it := range doc.Items() {
		id := canonID(it.Kind, it.Num)
		if idx.items[id] != nil {
			return idx, fmt.Errorf("%w: item %s appears twice", ErrBacklogMerge, id)
		}
		idx.items[id] = it
		idx.order = append(idx.order, id)
	}
	return idx, nil
}

func canonID(k backlog.Kind, n int) string { return fmt.Sprintf("%c-%d", k, n) }

// sameItem compares what a person sees of an item: section and lines.
func sameItem(a, b *backlog.Item) bool {
	return a.Status == b.Status && a.Checked == b.Checked && a.Title == b.Title &&
		a.Priority == b.Priority && slices.Equal(a.Tags, b.Tags) && a.Owner == b.Owner &&
		a.Size == b.Size && a.FP == b.FP && slices.Equal(a.Notes, b.Notes) && slices.Equal(a.Body, b.Body)
}

func cloneItem(it *backlog.Item) backlog.Item {
	c := *it
	c.Tags = slices.Clone(it.Tags)
	c.Notes = slices.Clone(it.Notes)
	c.Body = slices.Clone(it.Body)
	return c
}

// itemRe matches an item line, as the backlog parser does.
var itemRe = regexp.MustCompile(`^- \[[ xX]\] ([DT])-(\d+)(?: .*)?$`)

// srcLine is one physical line with its terminator.
type srcLine struct{ text, eol string }

func splitSrc(b []byte) []srcLine {
	var out []srcLine
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out = append(out, srcLine{text: string(b)})
			break
		}
		text, eol := b[:i], "\n"
		if i > 0 && b[i-1] == '\r' {
			text, eol = b[:i-1], "\r\n"
		}
		out = append(out, srcLine{string(text), eol})
		b = b[i+1:]
	}
	return out
}

// itemSpan is the line range [start, end) of one item with its body.
type itemSpan struct {
	id         string
	start, end int
}

// itemSpans finds the items of src the way backlog.Parse does: item lines
// inside a status section and outside code fences, each with the indented
// body lines (and blank lines between them) that follow it.
func itemSpans(lines []srcLine) []itemSpan {
	var spans []itemSpan
	inSection, inFence := false, false
	for i := 0; i < len(lines); i++ {
		text := lines[i].text
		fence := strings.HasPrefix(strings.TrimSpace(text), "```")
		if fence {
			inFence = !inFence
		}
		if fence || inFence {
			continue
		}
		if lvl := headingLevel(text); lvl > 0 {
			if lvl <= 2 {
				inSection = false
			}
			if lvl == 2 {
				_, inSection = backlog.ParseStatus(strings.TrimSpace(text[2:]))
			}
			continue
		}
		m := itemRe.FindStringSubmatch(text)
		if m == nil || !inSection {
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		end := i + 1
		for j := i + 1; j < len(lines); j++ {
			t := lines[j].text
			if strings.TrimSpace(t) == "" {
				continue
			}
			if !strings.HasPrefix(t, "  ") && !strings.HasPrefix(t, "\t") {
				break
			}
			end = j + 1
		}
		spans = append(spans, itemSpan{id: canonID(backlog.Kind(m[1][0]), n), start: i, end: end})
		i = end - 1
	}
	return spans
}

func headingLevel(text string) int {
	n := 0
	for n < len(text) && text[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(text) && text[n] != ' ' && text[n] != '\t') {
		return 0
	}
	return n
}

// removeItems returns src without the items in ids (item line and body).
func removeItems(src []byte, ids map[string]bool) []byte {
	if len(ids) == 0 {
		return src
	}
	lines := splitSrc(src)
	skip := map[int]bool{}
	for _, s := range itemSpans(lines) {
		if ids[s.id] {
			for i := s.start; i < s.end; i++ {
				skip[i] = true
			}
		}
	}
	var out bytes.Buffer
	for i, l := range lines {
		if !skip[i] {
			out.WriteString(l.text + l.eol)
		}
	}
	return out.Bytes()
}

// itemLine returns the item line of id in src, or "".
func itemLine(src []byte, id string) string {
	lines := splitSrc(src)
	for _, s := range itemSpans(lines) {
		if s.id == id {
			return lines[s.start].text
		}
	}
	return ""
}

// summarize describes the change from old to cur BACKLOG.md for a
// bookkeeping commit subject: "T-12 -> Done, T-13 added".
func summarize(old, cur []byte) string {
	o, err1 := indexItems(old)
	c, err2 := indexItems(cur)
	if err1 != nil || err2 != nil {
		return "update"
	}
	var parts []string
	for _, id := range sortedIDs(o, c) {
		oi, ci := o.items[id], c.items[id]
		switch {
		case oi == nil:
			parts = append(parts, id+" added")
		case ci == nil:
			parts = append(parts, id+" removed")
		case oi.Status != ci.Status:
			parts = append(parts, id+" -> "+ci.Status.Title())
		case !sameItem(oi, ci):
			parts = append(parts, id+" edited")
		}
	}
	const show = 4
	switch {
	case len(parts) == 0:
		return "update"
	case len(parts) > show:
		return strings.Join(parts[:show], ", ") + fmt.Sprintf(" (+%d more)", len(parts)-show)
	}
	return strings.Join(parts, ", ")
}

// sortedIDs is the union of the IDs, decisions first, then by number.
func sortedIDs(idx ...itemIndex) []string {
	type key struct {
		kind byte
		num  int
	}
	seen := map[string]key{}
	for _, x := range idx {
		for id, it := range x.items {
			seen[id] = key{byte(it.Kind), it.Num}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		ka, kb := seen[a], seen[b]
		if ka.kind != kb.kind {
			return int(ka.kind) - int(kb.kind)
		}
		return ka.num - kb.num
	})
	return ids
}
