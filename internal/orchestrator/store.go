package orchestrator

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"baton/internal/settings"
)

// threadKey is the setting that names the current thread.
const threadKey = "orchestrator_thread"

// Message is one row of the chat.
type Message struct {
	ID       int64     `json:"id"`
	Thread   string    `json:"thread"`
	Role     string    `json:"role"` // user | assistant
	Text     string    `json:"text"`
	Proposal *Proposal `json:"proposal,omitempty"`
	State    string    `json:"state,omitempty"`
	Result   *Result   `json:"result,omitempty"`
	Source   string    `json:"source,omitempty"`
	CostUSD  float64   `json:"cost_usd,omitempty"`
	Created  time.Time `json:"created"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// telegramThreadKey is the setting that names the Telegram thread: a thread of its own, so what is
// said on the phone never shows up in the browser chat (and the other way round).
const telegramThreadKey = "telegram_thread"

// webThreadPrefix starts the id of every conversation of the browser chat (webThread).
const webThreadPrefix = "w"

// Thread is the current thread's id; a new one is made when none exists.
func (s *Service) Thread() string { return s.threadFor(threadKey) }

// TelegramThread is the Telegram chat's current thread.
func (s *Service) TelegramThread() string { return s.threadFor(telegramThreadKey) }

func (s *Service) threadFor(key string) string {
	if t := settings.Get(s.DB, key, ""); t != "" {
		return t
	}
	return s.newThread(key)
}

func (s *Service) newThread(key string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	prefix := "t"
	if key == threadKey {
		prefix = webThreadPrefix
	}
	t := fmt.Sprintf("%s%d-%s", prefix, s.now().Unix(), hex.EncodeToString(b))
	_ = settings.Set(s.DB, key, t)
	return t
}

// Clear starts a new thread; the old messages stay in the table.
func (s *Service) Clear() string { return s.newThread(threadKey) }

// ClearTelegram starts a new Telegram thread (the old cards stop working).
func (s *Service) ClearTelegram() string { return s.newThread(telegramThreadKey) }

func (s *Service) insert(m Message) (int64, error) {
	prop := ""
	if m.Proposal != nil {
		b, err := json.Marshal(m.Proposal)
		if err != nil {
			return 0, fmt.Errorf("orchestrator: encode proposal: %w", err)
		}
		prop = string(b)
	}
	res := ""
	if m.Result != nil {
		b, err := json.Marshal(m.Result)
		if err != nil {
			return 0, fmt.Errorf("orchestrator: encode result: %w", err)
		}
		res = string(b)
	}
	r, err := s.DB.Exec(`INSERT INTO orchestrator_messages (thread, role, text, proposal, state, result, source, cost_usd, created)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.Thread, m.Role, m.Text, prop, m.State, res, m.Source, m.CostUSD, s.now().Unix())
	if err != nil {
		return 0, fmt.Errorf("orchestrator: store message: %w", err)
	}
	return r.LastInsertId()
}

// Messages returns the thread's messages, oldest first, at most limit (the
// newest ones).
func (s *Service) Messages(thread string, limit int) ([]Message, error) {
	return s.messagesUpTo(thread, 0, limit)
}

// messagesUpTo is Messages limited to ids <= upTo (0 = no bound): the newest limit of those.
func (s *Service) messagesUpTo(thread string, upTo int64, limit int) ([]Message, error) {
	if upTo <= 0 {
		upTo = math.MaxInt64
	}
	rows, err := s.DB.Query(`SELECT id, thread, role, text, proposal, state, result, source, cost_usd, created FROM
		(SELECT * FROM orchestrator_messages WHERE thread = ? AND id <= ? ORDER BY id DESC LIMIT ?) ORDER BY id`, thread, upTo, limit)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get returns one message.
func (s *Service) Get(id int64) (Message, error) {
	row := s.DB.QueryRow(`SELECT id, thread, role, text, proposal, state, result, source, cost_usd, created FROM orchestrator_messages WHERE id = ?`, id)
	m, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	return m, err
}

type scanner interface{ Scan(dest ...any) error }

func scanMessage(r scanner) (Message, error) {
	var m Message
	var prop, res string
	var created int64
	if err := r.Scan(&m.ID, &m.Thread, &m.Role, &m.Text, &prop, &m.State, &res, &m.Source, &m.CostUSD, &created); err != nil {
		return Message{}, err
	}
	m.Created = time.Unix(created, 0)
	if prop != "" {
		var p Proposal
		if err := json.Unmarshal([]byte(prop), &p); err == nil {
			m.Proposal = &p
		}
	}
	if res != "" {
		var r Result
		if err := json.Unmarshal([]byte(res), &r); err == nil {
			m.Result = &r
		}
	}
	return m, nil
}

// setOutcome records how acting on a proposal went.
func (s *Service) setOutcome(id int64, state string, res Result) error {
	b, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("orchestrator: encode result: %w", err)
	}
	if _, err := s.DB.Exec(`UPDATE orchestrator_messages SET state = ?, result = ? WHERE id = ? AND state IN ('proposed', 'applying')`, state, string(b), id); err != nil {
		return fmt.Errorf("orchestrator: store result: %w", err)
	}
	return nil
}

// claim takes the card for one Apply: proposed -> applying in one statement, so of any number of
// concurrent or repeated clicks exactly one gets it.
func (s *Service) claim(id int64) error {
	r, err := s.DB.Exec(`UPDATE orchestrator_messages SET state = ? WHERE id = ? AND state = ?`, StateApplying, id, StateProposed)
	if err != nil {
		return fmt.Errorf("orchestrator: claim: %w", err)
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return ErrNotProposed
	}
	return nil
}

// unclaim gives the card back after an Apply that filed nothing.
func (s *Service) unclaim(id int64) {
	if _, err := s.DB.Exec(`UPDATE orchestrator_messages SET state = ? WHERE id = ? AND state = ?`, StateProposed, id, StateApplying); err != nil {
		s.log().Warn("orchestrator: could not release a card", "id", id, "err", err)
	}
}

// SpentToday is what the orchestrator's model calls cost since local midnight.
func (s *Service) SpentToday() (float64, error) {
	n := s.now()
	start := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, n.Location())
	var usd float64
	if err := s.DB.QueryRow(`SELECT COALESCE(SUM(cost_usd), 0) FROM orchestrator_messages WHERE created >= ?`, start.Unix()).Scan(&usd); err != nil {
		return 0, fmt.Errorf("orchestrator: spent today: %w", err)
	}
	return usd, nil
}
