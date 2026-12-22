package backlog

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// Problem is a parse finding. Problems are reported, never fixed.
type Problem struct {
	Line int // 1-based
	Msg  string
}

// line is one physical line: text without terminator, plus the terminator
// ("\n", "\r\n" or "" for a last line without newline).
type line struct {
	text, eol string
}

// block is either one raw line (item == nil) or one item with its body lines.
type block struct {
	lines []line // original lines; nil for items created in memory
	item  *Item
	orig  *Item // snapshot at parse time, to detect changes
	// bodyInline: a body line holds an inline-key note, so the original body
	// lines cannot be reused when only the item line changes.
	bodyInline bool

	// headings
	level  int // 0 = not a heading
	status Status
	known  bool // level-2 heading naming a status section
}

func (b *block) isBlank() bool {
	return b.item == nil && len(b.lines) == 1 && strings.TrimSpace(b.lines[0].text) == ""
}

// endsSection reports whether b terminates the extent of a section.
func (b *block) endsSection() bool { return b.level == 1 || b.level == 2 }

// Document is a parsed BACKLOG.md.
type Document struct {
	// ReservedMax holds the highest number per kind used outside this file
	// (e.g. in docs/backlog-archive.md). NextNum never returns a number at or
	// below it.
	ReservedMax map[Kind]int

	blocks     []*block
	eol        string
	noFinalEOL bool
	strayMax   map[Kind]int // IDs seen on item lines outside status sections
	problems   []Problem
}

// New returns an empty backlog with the header and all six sections.
func New() *Document {
	var b strings.Builder
	b.WriteString("# Backlog\n")
	for _, s := range AllStatuses {
		b.WriteString("\n## " + s.Title() + "\n")
	}
	d, _ := Parse([]byte(b.String()))
	return d
}

func splitLines(b []byte) []line {
	var out []line
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out = append(out, line{text: string(b)})
			break
		}
		text, eol := b[:i], "\n"
		if i > 0 && b[i-1] == '\r' {
			text, eol = b[:i-1], "\r\n"
		}
		out = append(out, line{text: string(text), eol: eol})
		b = b[i+1:]
	}
	return out
}

func headingLevel(text string) int {
	n := 0
	for n < len(text) && text[n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return 0
	}
	if n < len(text) && text[n] != ' ' && text[n] != '\t' {
		return 0
	}
	return n
}

func isBodyLine(text string) bool {
	return (strings.HasPrefix(text, "  ") || strings.HasPrefix(text, "\t")) && strings.TrimSpace(text) != ""
}

// Parse reads a BACKLOG.md. It never fails: unknown content is kept as is and
// anything suspicious is returned as a Problem.
func Parse(b []byte) (*Document, []Problem) {
	d := &Document{ReservedMax: map[Kind]int{}, strayMax: map[Kind]int{}, eol: "\n"}
	lines := splitLines(b)
	for _, l := range lines {
		if l.eol != "" {
			d.eol = l.eol
			break
		}
	}
	if n := len(lines); n > 0 && lines[n-1].eol == "" {
		d.noFinalEOL = true
	}

	type seen struct{ line int }
	ids := map[string]seen{}
	sections := map[Status]int{}
	var cur Status
	inSection, inFence := false, false

	for i := 0; i < len(lines); i++ {
		l := lines[i]
		lineNo := i + 1
		fence := strings.HasPrefix(strings.TrimSpace(l.text), "```")
		if fence {
			inFence = !inFence
		}
		if fence || inFence {
			d.blocks = append(d.blocks, &block{lines: []line{l}})
			continue
		}
		if lvl := headingLevel(l.text); lvl > 0 {
			blk := &block{lines: []line{l}, level: lvl}
			if lvl <= 2 {
				inSection = false
			}
			if lvl == 2 {
				if s, ok := ParseStatus(strings.TrimSpace(l.text[2:])); ok {
					blk.status, blk.known = s, true
					cur, inSection = s, true
					if first, dup := sections[s]; dup {
						d.problems = append(d.problems, Problem{lineNo, fmt.Sprintf("section %q repeated (first at line %d)", s.Title(), first)})
					} else {
						sections[s] = lineNo
					}
				}
			}
			d.blocks = append(d.blocks, blk)
			continue
		}
		m := itemRe.FindStringSubmatch(l.text)
		var num int
		var err error
		if m != nil {
			num, err = strconv.Atoi(m[3])
		}
		if m == nil || err != nil {
			if _, _, isNote := parseBodyLine(l.text); inSection && isNote && isBodyLine(l.text) {
				d.problems = append(d.problems, Problem{lineNo, "indented note line is not attached to an item; kept as is"})
			}
			d.blocks = append(d.blocks, &block{lines: []line{l}})
			continue
		}
		kind := Kind(m[2][0])
		if !inSection {
			d.strayMax[kind] = max(d.strayMax[kind], num)
			d.problems = append(d.problems, Problem{lineNo, fmt.Sprintf("item %s-%d is outside a status section; ignored", m[2], num)})
			d.blocks = append(d.blocks, &block{lines: []line{l}})
			continue
		}
		it := &Item{
			ID:      m[2] + "-" + m[3],
			Kind:    kind,
			Num:     num,
			Checked: m[1] != " ",
			Status:  cur,
		}
		parseItemRest(it, m[4])
		blk := &block{lines: []line{l}, item: it}
		i = parseBody(blk, lines, i)
		key := fmt.Sprintf("%c-%d", kind, num)
		if first, dup := ids[key]; dup {
			d.problems = append(d.problems, Problem{lineNo, fmt.Sprintf("duplicate ID %s (first at line %d)", it.ID, first.line)})
		} else {
			ids[key] = seen{lineNo}
		}
		blk.orig = it.clone()
		d.blocks = append(d.blocks, blk)
	}
	return d, d.problems
}

// parseBody consumes the body lines of the item on lines[i] into blk and
// returns the index of the last consumed line. Blank lines belong to the body
// while the next non-blank line is indented; trailing blank lines do not. A
// blank run between two body text lines is kept in Body as "" entries.
func parseBody(blk *block, lines []line, i int) int {
	it := blk.item
	lastText := false
	for j := i + 1; j < len(lines); j++ {
		t := lines[j].text
		if strings.TrimSpace(t) == "" {
			continue
		}
		if !isBodyLine(t) {
			break
		}
		blanks := j - i - 1
		blk.lines = append(blk.lines, lines[i+1:j+1]...)
		i = j
		n, raw, ok := parseBodyLine(t)
		if ok {
			it.Notes = append(it.Notes, n)
			blk.bodyInline = blk.bodyInline || isInlineKey(n.Key)
			lastText = false
			continue
		}
		if lastText {
			for range blanks {
				it.Body = append(it.Body, "")
			}
		}
		it.Body = append(it.Body, raw)
		lastText = true
	}
	return i
}

// Problems returns the problems found when the document was parsed.
func (d *Document) Problems() []Problem { return d.problems }

// Items returns all items in document order.
func (d *Document) Items() []*Item {
	var out []*Item
	for _, b := range d.blocks {
		if b.item != nil {
			out = append(out, b.item)
		}
	}
	return out
}

// Find returns the first item with the given ID, or nil.
func (d *Document) Find(id string) *Item {
	if b := d.findBlock(id); b != nil {
		return b.item
	}
	return nil
}

func parseID(id string) (Kind, int, bool) {
	if len(id) < 3 || (id[0] != 'D' && id[0] != 'T') || id[1] != '-' {
		return 0, 0, false
	}
	n, err := strconv.Atoi(id[2:])
	if err != nil || n < 0 {
		return 0, 0, false
	}
	return Kind(id[0]), n, true
}

func (d *Document) findBlock(id string) *block {
	k, n, ok := parseID(strings.TrimSpace(id))
	if !ok {
		return nil
	}
	for _, b := range d.blocks {
		if b.item != nil && b.item.Kind == k && b.item.Num == n {
			return b
		}
	}
	return nil
}

// NextNum returns the next free number for kind k, considering items in the
// file, stray item lines and ReservedMax.
func (d *Document) NextNum(k Kind) int {
	m := max(d.ReservedMax[k], d.strayMax[k])
	for _, b := range d.blocks {
		if b.item != nil && b.item.Kind == k {
			m = max(m, b.item.Num)
		}
	}
	return m + 1
}

// render returns the lines of b: original lines if unchanged, else rendered.
func (b *block) render() []line {
	if b.item == nil || (b.orig != nil && b.lines != nil && sameContent(b.item, b.orig)) {
		return b.lines
	}
	rendered := b.item.render()
	out := []line{{text: rendered[0]}}
	if b.orig != nil && len(b.lines) > 0 && !b.bodyInline && sameBody(b.item, b.orig) {
		// Only the item line changed: keep the body bytes (blank lines, order).
		return append(out, b.lines[1:]...)
	}
	for _, t := range rendered[1:] {
		out = append(out, line{text: t})
	}
	return out
}

// Bytes serializes the document. Unchanged items and non-item lines are
// emitted from their original bytes.
func (d *Document) Bytes() []byte {
	var all []line
	for _, b := range d.blocks {
		all = append(all, b.render()...)
	}
	var out bytes.Buffer
	for i, l := range all {
		out.WriteString(l.text)
		eol := l.eol
		switch {
		case i == len(all)-1 && d.noFinalEOL:
			eol = ""
		case eol == "":
			eol = d.eol
		}
		out.WriteString(eol)
	}
	return out.Bytes()
}
