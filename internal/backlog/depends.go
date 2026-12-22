package backlog

import (
	"regexp"
	"strings"
)

// An item depends on other tasks of the same backlog when its title or body
// says so: "After T-1", "After T-1 and T-2", "After T-1, T-2", "Depends: T-1,
// T-2" or "Depends on: T-1" (case-insensitive). Nothing is added to the file
// format: the dependencies are read from the text that is already there.
// D- ids are ignored (a decision is the owner's to answer, not a task to wait for).
var (
	idList    = `[DT]-\d+(?:(?:\s*,\s*and\s+|\s*[,;&]\s*|\s+and\s+)[DT]-\d+)*`
	dependsRe = regexp.MustCompile(`(?i)(?:\bafter\s+|\bdepends(?:\s+on)?\s*:\s*)(` + idList + `)`)
	taskIDRe  = regexp.MustCompile(`(?i)\b[DT]-\d+`)
)

// Dependencies returns the ids of the tasks it waits for, upper-cased, in the
// order named, without duplicates, without itself and without D- ids.
func (it *Item) Dependencies() []string {
	var out []string
	seen := map[string]bool{it.ID: true}
	scan := func(text string) {
		for _, m := range dependsRe.FindAllStringSubmatch(text, -1) {
			for _, id := range taskIDRe.FindAllString(m[1], -1) {
				id = strings.ToUpper(id)
				if id[0] == 'T' && !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	scan(it.Title)
	for _, l := range it.Body {
		scan(l)
	}
	return out
}

// Waiting returns the dependencies of it that are not Done yet, in the
// order they are named. A dependency that is not in the file counts as Done:
// Done items are archived out of BACKLOG.md.
func (d *Document) Waiting(it *Item) []string {
	var out []string
	for _, id := range it.Dependencies() {
		if dep := d.Find(id); dep != nil && dep.Status != Done {
			out = append(out, id)
		}
	}
	return out
}

// InCycle reports whether it waits, directly or through other unfinished
// tasks, for itself: A after B and B after A never runs. Only tasks that are
// in the file and not Done are followed.
func (d *Document) InCycle(it *Item) bool {
	seen := map[string]bool{}
	var walk func(cur *Item) bool
	walk = func(cur *Item) bool {
		for _, id := range cur.Dependencies() {
			if id == it.ID {
				return true
			}
			dep := d.Find(id)
			if dep == nil || dep.Status == Done || seen[id] {
				continue
			}
			seen[id] = true
			if walk(dep) {
				return true
			}
		}
		return false
	}
	return walk(it)
}
