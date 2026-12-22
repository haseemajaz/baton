package orchestrator

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"baton/internal/settings"
)

// Limits of the conversation list.
const (
	maxThreads     = 50
	threadTitleMax = 100
)

// Models are the models a browser message may ask for besides the configured one. Every one of them
// runs under the same per-message and daily caps.
var Models = []string{"haiku", "sonnet", "opus"}

// ThreadInfo is one past conversation of the browser chat.
type ThreadInfo struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"` // its first message, clipped
	Messages int       `json:"messages"`
	Updated  time.Time `json:"updated"`
	Current  bool      `json:"current"`
}

// webThread reports whether a conversation belongs to the browser chat: its id says so, or it is the
// current one. Ids from before the prefix do not tell the browser's from Telegram's, so those stay
// hidden: a Telegram card filed from the browser would lose its #held and its risk tags.
func webThread(id, current string) bool {
	return id != "" && (id == current || strings.HasPrefix(id, webThreadPrefix))
}

// Threads lists the browser's conversations, the newest first, at most maxThreads; query keeps those
// with a message that contains it, whatever its case.
func (s *Service) Threads(query string) ([]ThreadInfo, error) {
	// Read before the query: its open rows hold the only database connection.
	current := settings.Get(s.DB, threadKey, "")
	rows, err := s.DB.Query(`SELECT thread, role, text, created FROM orchestrator_messages
		WHERE thread = ? OR substr(thread, 1, ?) = ? ORDER BY id`, current, len(webThreadPrefix), webThreadPrefix)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: threads: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type entry struct {
		ThreadInfo
		last  int
		match bool
	}
	query = strings.ToLower(strings.TrimSpace(query))
	byID := map[string]*entry{}
	for n := 0; rows.Next(); n++ {
		var id, role, text string
		var created int64
		if err := rows.Scan(&id, &role, &text, &created); err != nil {
			return nil, fmt.Errorf("orchestrator: threads: %w", err)
		}
		t := byID[id]
		if t == nil {
			t = &entry{ThreadInfo: ThreadInfo{ID: id, Current: id == current}}
			byID[id] = t
		}
		if t.Title == "" && role == "user" {
			t.Title = clip(strings.Join(strings.Fields(text), " "), threadTitleMax)
		}
		t.Messages++
		t.last, t.Updated = n, time.Unix(created, 0)
		t.match = t.match || strings.Contains(strings.ToLower(text), query)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("orchestrator: threads: %w", err)
	}
	found := slices.DeleteFunc(slices.Collect(maps.Values(byID)), func(t *entry) bool { return !t.match })
	slices.SortFunc(found, func(a, b *entry) int { return b.last - a.last })
	out := []ThreadInfo{}
	for _, t := range found[:min(len(found), maxThreads)] {
		out = append(out, t.ThreadInfo)
	}
	return out, nil
}

// OpenThread makes a past conversation the browser's current one. Telegram's own is refused: what is
// said in the browser would become context of what Baton says there.
func (s *Service) OpenThread(id string) error {
	if !webThread(id, settings.Get(s.DB, threadKey, "")) {
		return ErrNotFound
	}
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM orchestrator_messages WHERE thread = ?`, id).Scan(&n); err != nil {
		return fmt.Errorf("orchestrator: open thread: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return settings.Set(s.DB, threadKey, id)
}

// WebChannelWith is the browser chat with a model chosen for one message ("" = the configured one).
func (s *Service) WebChannelWith(model string) (Channel, error) {
	ch := WebChannel
	if model != "" && model != s.Cfg.Orchestrator.Model && !slices.Contains(Models, model) {
		return ch, fmt.Errorf("%w: unknown model; choose one of %s", ErrInvalid, strings.Join(Models, ", "))
	}
	ch.Model = model
	return ch, nil
}
