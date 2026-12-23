package connectors

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"baton/internal/credentials"
	"baton/internal/notify"
)

// Notifier returns a notify.Sender that sends through Telegram using the
// stored bot token and the telegram connector's chat_id, both read at send
// time (so setting them needs no restart). host is server.public_host: the
// only link target messages may carry.
func (r *Registry) Notifier(host string) notify.Sender {
	return notify.SenderFunc(func(title, body string) error {
		if r.Creds == nil {
			return fmt.Errorf("telegram: no credential store: %w", notify.ErrNotSet)
		}
		tok, err := r.Creds.Get("telegram-token")
		if errors.Is(err, credentials.ErrNotFound) {
			return fmt.Errorf("telegram: bot token %w", notify.ErrNotSet)
		}
		if err != nil {
			return errors.New("telegram: the bot token cannot be read")
		}
		rw, err := r.load("telegram")
		if err != nil {
			return err
		}
		chat := r.effective("telegram", rw.cfg)["chat_id"]
		return notify.Telegram{Token: tok, Chat: chat, HTTP: r.http(), Host: host}.Send(title, body)
	})
}

// CanNotify reports that a message has somewhere to go: Telegram with its token and chat, or any
// other notification channel that is set up.
func (r *Registry) CanNotify(host string) bool {
	if len(r.Channels(host)) > 0 {
		return true
	}
	if r.Creds == nil {
		return false
	}
	tok, err := r.Creds.Get("telegram-token")
	if err != nil || tok == "" {
		return false
	}
	rw, err := r.load("telegram")
	return err == nil && strings.TrimSpace(r.effective("telegram", rw.cfg)["chat_id"]) != ""
}

// TelegramLink is what the two-way chat needs: the bot token, the chat it listens to and the one
// user it obeys there.
type TelegramLink struct {
	Token string
	// Chat is the numeric chat id; User the numeric user id recorded when the chat was picked
	// (0 = none: only a private chat with chat id == user id is obeyed).
	Chat, User int64
}

// TelegramLink reads the token and the chat settings now. It fails when the token is not set or
// chat_id is not a number; the token never appears in the error.
func (r *Registry) TelegramLink() (TelegramLink, error) {
	if r.Creds == nil {
		return TelegramLink{}, errors.New("telegram: no credential store")
	}
	tok, err := r.Creds.Get("telegram-token")
	if err != nil || tok == "" {
		return TelegramLink{}, errors.New("telegram: bot token not set")
	}
	rw, err := r.load("telegram")
	if err != nil {
		return TelegramLink{}, err
	}
	cfg := r.effective("telegram", rw.cfg)
	chat, err := strconv.ParseInt(strings.TrimSpace(cfg["chat_id"]), 10, 64)
	if err != nil || chat == 0 {
		return TelegramLink{}, errors.New("telegram: chat_id is not set or not a number")
	}
	l := TelegramLink{Token: tok, Chat: chat}
	if u := strings.TrimSpace(cfg["user_id"]); u != "" {
		if l.User, err = strconv.ParseInt(u, 10, 64); err != nil {
			return TelegramLink{}, errors.New("telegram: user_id is not a number")
		}
	}
	return l, nil
}

// TelegramWordActive reports whether chat discovery waits for a word. The two-way poller stands
// back meanwhile: discovery reads the same updates and must see the word before anyone consumes it.
func (r *Registry) TelegramWordActive() bool { return r.activeTelegramWord() != "" }
