package backlog

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Add assigns the next ID for it.Kind (default 'T'), appends the item to the
// end of its status section (creating the section if missing) and returns the
// stored item.
func (d *Document) Add(it Item) *Item {
	n := it.clone()
	if n.Kind != KindDecision {
		n.Kind = KindTask
	}
	n.Num = d.NextNum(n.Kind)
	n.ID = fmt.Sprintf("%c-%d", n.Kind, n.Num)
	if n.Status < NeedsDecision || n.Status > Done {
		n.Status = Ready
	}
	n.Checked = n.Status == Done
	d.insertIntoSection(n.Status, &block{item: n})
	return n
}

// lookup finds the single block for id. Unknown and duplicated IDs are errors.
func (d *Document) lookup(id string) (int, *block, error) {
	k, n, ok := parseID(strings.TrimSpace(id))
	if !ok {
		return -1, nil, fmt.Errorf("backlog: invalid item ID %q", id)
	}
	idx, count := -1, 0
	for i, b := range d.blocks {
		if b.item != nil && b.item.Kind == k && b.item.Num == n {
			if idx < 0 {
				idx = i
			}
			count++
		}
	}
	switch {
	case count == 0:
		return -1, nil, fmt.Errorf("backlog: item %s not found", id)
	case count > 1:
		return -1, nil, fmt.Errorf("backlog: item %s appears %d times; fix BACKLOG.md by hand", id, count)
	}
	return idx, d.blocks[idx], nil
}

// Move moves item id to the end of section to. Moving into Done checks the
// box, moving out of Done unchecks it.
func (d *Document) Move(id string, to Status) error {
	if to < NeedsDecision || to > Done {
		return fmt.Errorf("backlog: invalid status %d", to)
	}
	idx, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	d.move(idx, b, to)
	return nil
}

func (d *Document) move(idx int, b *block, to Status) {
	b.item.Checked = to == Done
	if b.item.Status == to {
		return
	}
	d.blocks = slices.Delete(d.blocks, idx, idx+1)
	b.item.Status = to
	d.insertIntoSection(to, b)
}

// Decide records an answer: moves the item to Done, checks it and sets the
// note `Decision: <answer> (YYYY-MM-DD)`. Works for D- and T- items.
func (d *Document) Decide(id, answer string, day time.Time) error {
	idx, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	answer = clean(answer)
	if answer == "" {
		return fmt.Errorf("backlog: empty decision for %s", id)
	}
	setNote(b.item, KeyDecision, answer+" ("+day.Format(time.DateOnly)+")")
	d.move(idx, b, Done)
	return nil
}

// SetNote sets note key on item id, replacing an existing note with the same
// key. An empty text removes the note.
func (d *Document) SetNote(id, key, text string) error {
	if !IsNoteKey(key) {
		return fmt.Errorf("backlog: unknown note key %q (known: %s)", key, strings.Join(NoteKeys, ", "))
	}
	_, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	setNote(b.item, key, clean(text))
	return nil
}

// AddTag adds tag (without '#') to item id; it is not an error when the item has it already.
func (d *Document) AddTag(id, tag string) error {
	_, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	tag = strings.TrimPrefix(tag, "#")
	if tag != "" && !slices.Contains(b.item.Tags, tag) {
		b.item.Tags = append(slices.Clone(b.item.Tags), tag)
	}
	return nil
}

// RemoveTag removes tag (without '#') from item id; it is not an error when the item has none.
func (d *Document) RemoveTag(id, tag string) error {
	_, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	tag = strings.TrimPrefix(tag, "#")
	if slices.Contains(b.item.Tags, tag) {
		b.item.Tags = slices.DeleteFunc(slices.Clone(b.item.Tags), func(t string) bool { return t == tag })
	}
	return nil
}

func setNote(it *Item, key, text string) {
	i := slices.IndexFunc(it.Notes, func(n Note) bool { return n.Key == key })
	switch {
	case text == "" && i >= 0:
		it.Notes = slices.Delete(slices.Clone(it.Notes), i, i+1)
	case text == "":
	case i >= 0:
		it.Notes = slices.Clone(it.Notes)
		it.Notes[i].Text = text
	default:
		it.Notes = append(slices.Clone(it.Notes), Note{Key: key, Text: text})
	}
}

// ArchiveDone removes the oldest Done items (topmost first) so that at most
// keep remain, and returns their lines (no line endings), oldest first.
// Removed numbers stay reserved in ReservedMax.
func (d *Document) ArchiveDone(keep int) []string {
	keep = max(keep, 0)
	var done []int
	for i, b := range d.blocks {
		if b.item != nil && b.item.Status == Done {
			done = append(done, i)
		}
	}
	excess := len(done) - keep
	if excess <= 0 {
		return nil
	}
	var out []string
	drop := map[int]bool{}
	for _, i := range done[:excess] {
		b := d.blocks[i]
		for _, l := range b.render() {
			out = append(out, l.text)
		}
		d.ReservedMax[b.item.Kind] = max(d.ReservedMax[b.item.Kind], b.item.Num)
		drop[i] = true
	}
	kept := d.blocks[:0:0]
	for i, b := range d.blocks {
		if !drop[i] {
			kept = append(kept, b)
		}
	}
	d.blocks = kept
	return out
}

func rawBlock(text string) *block { return &block{lines: []line{{text: text}}} }

func headingBlock(s Status) *block {
	b := rawBlock("## " + s.Title())
	b.level, b.status, b.known = 2, s, true
	return b
}

// insertIntoSection appends b at the end of the items of section s, creating
// the section at its fixed position if it is missing.
func (d *Document) insertIntoSection(s Status, b *block) {
	h := slices.IndexFunc(d.blocks, func(x *block) bool { return x.known && x.status == s })
	if h >= 0 {
		pos := h + 1
		for i := h + 1; i < len(d.blocks) && !d.blocks[i].endsSection(); i++ {
			if d.blocks[i].item != nil {
				pos = i + 1
			}
		}
		d.blocks = slices.Insert(d.blocks, pos, b)
		return
	}
	d.createSection(s, b)
}

func (d *Document) createSection(s Status, b *block) {
	if len(d.blocks) == 0 {
		d.blocks = []*block{rawBlock("# Backlog"), rawBlock("")}
	}
	// Before the first later section, if any.
	for i, x := range d.blocks {
		if x.known && x.status > s {
			d.blocks = slices.Insert(d.blocks, i, headingBlock(s), b, rawBlock(""))
			return
		}
	}
	// After the extent of the last earlier section, else at the end.
	pos := len(d.blocks)
	last := -1
	for i, x := range d.blocks {
		if x.known && x.status < s {
			last = i
		}
	}
	if last >= 0 {
		pos = last + 1
		for pos < len(d.blocks) && !d.blocks[pos].endsSection() {
			pos++
		}
	}
	var ins []*block
	if pos > 0 && !d.blocks[pos-1].isBlank() {
		ins = append(ins, rawBlock(""))
	}
	ins = append(ins, headingBlock(s), b)
	if pos < len(d.blocks) {
		ins = append(ins, rawBlock(""))
	}
	d.blocks = slices.Insert(d.blocks, pos, ins...)
}
