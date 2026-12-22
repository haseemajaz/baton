package backlog

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The owner's comments on an item are body lines of their own shape:
//
//	>> owner 2026-12-22 08:45: first line
//	>> | next line
//
// They travel with the item (moves, merges, archive) and an older Baton shows them as plain text.
// The ">>" is the authority mark: only AddComment writes it, and text that does not come from the
// owner cannot carry it (QuoteBody strips leading quote marks, DefuseComments handles raw lines),
// so an agent cannot put words in the owner's mouth.
const (
	commentMark = ">> "
	commentCont = ">> |"
	commentTime = "2006-01-02 15:04"
)

// Limits of comments.
const (
	MaxComment      = 2000 // characters
	MaxCommentLines = 40
	MaxComments     = 50 // per item
)

var (
	commentRe = regexp.MustCompile(`^>> ([\w.-]+) (\d{4}-\d{2}-\d{2} \d{2}:\d{2}): (.*)$`)
	authorRe  = regexp.MustCompile(`^[\w.-]+$`)
)

// ErrComment marks a comment that is refused for what it is (empty, too long, too many).
var ErrComment = errors.New("comment refused")

// Comment is one comment of the owner's; At is "YYYY-MM-DD HH:MM" in the writer's time zone.
type Comment struct {
	By   string `json:"by"`
	At   string `json:"at"`
	Text string `json:"text"`
}

// SplitComments separates an item's body into its own text and the comments, oldest first.
func SplitComments(body []string) (rest []string, comments []Comment) {
	open := false // the previous line belongs to a comment
	for _, l := range body {
		if m := commentRe.FindStringSubmatch(l); m != nil {
			comments = append(comments, Comment{By: m[1], At: m[2], Text: m[3]})
			open = true
			continue
		}
		if t, ok := strings.CutPrefix(l, commentCont); ok && open {
			c := &comments[len(comments)-1]
			c.Text += "\n" + strings.TrimPrefix(t, " ")
			continue
		}
		open = false
		rest = append(rest, l)
	}
	return rest, comments
}

// CleanComment returns the text of a comment as it is stored, or ErrComment when it is empty or too
// long. A comment queued for another machine is checked with it before it is accepted.
func CleanComment(text string) (string, error) {
	text = strings.TrimSpace(stripControl(strings.ReplaceAll(text, "\r\n", "\n")))
	switch {
	case text == "":
		return "", fmt.Errorf("%w: it is empty", ErrComment)
	case utf8.RuneCountInString(text) > MaxComment || strings.Count(text, "\n") >= MaxCommentLines:
		return "", fmt.Errorf("%w: at most %d characters in %d lines", ErrComment, MaxComment, MaxCommentLines)
	}
	return text, nil
}

// AddComment appends the owner's comment to item id. Dependency phrases in it are defused: a remark
// like "after T-3" must not stop the item from running.
func (d *Document) AddComment(id, by string, at time.Time, text string) error {
	_, b, err := d.lookup(id)
	if err != nil {
		return err
	}
	if !authorRe.MatchString(by) {
		return fmt.Errorf("backlog: bad comment author %q", by)
	}
	text, err = CleanComment(text)
	if err != nil {
		return err
	}
	lines := strings.Split(text, "\n")
	if _, have := SplitComments(b.item.Body); len(have) >= MaxComments {
		return fmt.Errorf("%w: %s already has %d comments", ErrComment, id, MaxComments)
	}
	body := append([]string(nil), b.item.Body...)
	for i, l := range lines {
		l = strings.TrimRight(NeutralizeDeps(strings.ReplaceAll(l, "\t", "  ")), " ")
		if i == 0 {
			body = append(body, commentMark+by+" "+at.Format(commentTime)+": "+l)
			continue
		}
		body = append(body, strings.TrimRight(commentCont+" "+l, " "))
	}
	b.item.Body = body
	return nil
}

// DefuseComments rewrites raw body lines that would read as an owner's comment into plain quotes, for
// text an agent supplies.
func DefuseComments(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if t := strings.TrimLeft(l, " \t"); strings.HasPrefix(t, ">>") {
			l = "> " + strings.TrimLeft(t, "> ")
		}
		out = append(out, l)
	}
	return out
}
