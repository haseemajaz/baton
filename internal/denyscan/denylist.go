package denyscan

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
)

const (
	// rollBase is the multiplier of the rolling hash (the 64-bit FNV prime); arithmetic wraps at 2^64.
	rollBase uint64 = 1099511628211
	// MinTermLen is the shortest normalised term accepted: shorter ones hit everything.
	MinTermLen = 3
	maxTermLen = 128
)

// Entry is one denylist term as the scanner knows it.
type Entry struct {
	Len  int
	Roll uint64 // rolling hash of the normalised term
	SHA  string // hex SHA-256 of the normalised term
}

func roll(s string) uint64 {
	var h uint64
	for i := 0; i < len(s); i++ {
		h = h*rollBase + uint64(s[i])
	}
	return h
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Denylist is a set of terms, held as hashes (a rolling hash narrows the candidates, the SHA-256 confirms).
type Denylist struct {
	entries []Entry
	byLen   map[int]map[uint64][]string // length -> rolling hash -> SHA-256s
	lens    []int
	names   map[string]string // SHA-256 -> the plain term, only for a list built from plain terms
}

func newDenylist() *Denylist {
	return &Denylist{byLen: map[int]map[uint64][]string{}, names: map[string]string{}}
}

func (d *Denylist) add(e Entry) {
	if m := d.byLen[e.Len]; m == nil {
		d.byLen[e.Len] = map[uint64][]string{}
		d.lens = append(d.lens, e.Len)
		sort.Ints(d.lens)
	}
	for _, s := range d.byLen[e.Len][e.Roll] {
		if s == e.SHA {
			return
		}
	}
	d.byLen[e.Len][e.Roll] = append(d.byLen[e.Len][e.Roll], e.SHA)
	d.entries = append(d.entries, e)
}

// ParseTerms reads a plain denylist: one term per line, blank lines and "#" comment lines ignored, a
// trailing " # note" cut off. A term that normalises to fewer than MinTermLen characters is an error.
func ParseTerms(r io.Reader) (*Denylist, error) {
	d := newDenylist()
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, " #"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		t := Normalize(line)
		if len(t) < MinTermLen || len(t) > maxTermLen {
			// The term is not quoted: the list may be a CI secret and the error ends up in a log.
			return nil, fmt.Errorf("denylist line %d: a term normalises to %d characters, want %d to %d", n, len(t), MinTermLen, maxTermLen)
		}
		e := Entry{Len: len(t), Roll: roll(t), SHA: shaHex(t)}
		d.add(e)
		d.names[e.SHA] = t
	}
	return d, sc.Err()
}

// Merge adds the terms of other.
func (d *Denylist) Merge(other *Denylist) {
	for _, e := range other.entries {
		d.add(e)
	}
	for k, v := range other.names {
		d.names[k] = v
	}
}

// Len is the number of distinct terms.
func (d *Denylist) Len() int { return len(d.entries) }

// Label names a term for a report: the term itself.
func (d *Denylist) Label(sha string) string {
	if t, ok := d.names[sha]; ok {
		return t
	}
	return "#" + sha[:8]
}

// termID is the short id a redacted report uses for a term: "#" and the start of its SHA-256.
func termID(sha string) string { return "#" + sha[:8] }

// match is one occurrence of a term in a normalised text.
type match struct {
	start, end int
	sha        string
}

// find reports every occurrence of a term in norm (a Normalize result).
func (d *Denylist) find(norm string) []match {
	var out []match
	for _, l := range d.lens {
		if l > len(norm) {
			break
		}
		table := d.byLen[l]
		var pow uint64 = 1
		for i := 1; i < l; i++ {
			pow *= rollBase
		}
		var h uint64
		for i := 0; i < len(norm); i++ {
			if i >= l {
				h -= uint64(norm[i-l]) * pow
			}
			h = h*rollBase + uint64(norm[i])
			if i < l-1 {
				continue
			}
			shas, ok := table[h]
			if !ok {
				continue
			}
			window := norm[i-l+1 : i+1]
			for _, s := range shas {
				if shaHex(window) == s {
					out = append(out, match{i - l + 1, i + 1, s})
				}
			}
		}
	}
	return out
}
