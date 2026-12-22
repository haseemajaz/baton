package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"baton/internal/config"
)

// maxTelegramRunes is the longest message Send delivers.
const maxTelegramRunes = 500

// telegramAPI is the Bot API base URL.
const telegramAPI = "https://api.telegram.org"

// Sender delivers a notification. It is best effort: callers log the error.
type Sender interface {
	Send(title, body string) error
}

// SenderFunc adapts a function to Sender.
type SenderFunc func(title, body string) error

// Send calls f.
func (f SenderFunc) Send(title, body string) error { return f(title, body) }

// For returns the notifier for a role: tg in the server role (osascript when
// tg is nil), and the macOS osascript notifier otherwise. Telegram is a
// notification channel only; it never carries an action.
func For(role string, tg Sender) Sender {
	if role == config.RoleServer && tg != nil {
		return tg
	}
	return SenderFunc(Desktop)
}

// Telegram sends text messages through the Bot API.
type Telegram struct {
	Token string
	Chat  string
	HTTP  *http.Client
	// Host is the public host (server.public_host): the only link target that
	// may stay in a message, as https://Host.
	Host string
	// BaseURL overrides the API base (tests); "" = https://api.telegram.org.
	BaseURL string
}

// linkRe matches, in this order: a URL with a scheme, a www. link, and any
// bare dotted hostname-like token (t.me, evil.example, an IDN, an IPv4
// address; dots include the ideographic and fullwidth forms), which Telegram
// would turn into a link too. A token's last label must start with a letter
// for a name ("v1.2.3" and "$1.50" stay); IPv4 is matched on its own.
var linkRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+|\bwww\.\S+|` +
	`\d{1,3}(?:[.\x{3002}\x{FF0E}\x{FF61}]\d{1,3}){3}|` +
	`(?:[\p{L}\p{N}_-]+[.\x{3002}\x{FF0E}\x{FF61}])+\p{L}[\p{L}\p{N}-]*`)

// dotRe matches the dots of a hostname-like token.
var dotRe = regexp.MustCompile(`[.\x{3002}\x{FF0E}\x{FF61}]`)

// Format returns the text Send delivers: title and body on separate lines,
// control characters dropped, links other than https://Host removed and the
// result cut to 500 characters. It is text only: no markup is interpreted.
func (t Telegram) Format(title, body string) string {
	text := strings.TrimSpace(title)
	if b := strings.TrimSpace(body); b != "" {
		if text != "" {
			text += "\n"
		}
		text += b
	}
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= 0x20 && r != 0x7f {
			return r
		}
		return -1
	}, text)
	text = linkRe.ReplaceAllStringFunc(text, func(l string) string {
		if !strings.Contains(l, "://") && !strings.HasPrefix(strings.ToLower(l), "www.") {
			// A bare hostname: kept only when it is the public host, else
			// defanged so Telegram cannot link it.
			if t.Host != "" && strings.EqualFold(l, t.Host) {
				return l
			}
			return dotRe.ReplaceAllString(l, "[.]")
		}
		if t.Host != "" && allowedLink(l, t.Host) {
			return l
		}
		return "[link removed]"
	})
	if r := []rune(text); len(r) > maxTelegramRunes {
		text = string(r[:maxTelegramRunes-1]) + "…"
	}
	return text
}

func allowedLink(l, host string) bool {
	p := "https://" + strings.ToLower(host)
	lower := strings.ToLower(l)
	if !strings.HasPrefix(lower, p) {
		return false
	}
	rest := lower[len(p):]
	return rest == "" || strings.ContainsRune("/?#", rune(rest[0])) // not https://host.evil.com
}

// Send posts the message. Errors never contain the bot token (it is part of
// the request URL).
func (t Telegram) Send(title, body string) error {
	if t.Token == "" || t.Chat == "" {
		return errors.New("telegram: token and chat are required")
	}
	text := t.Format(title, body)
	if text == "" {
		return errors.New("telegram: empty message")
	}
	payload, err := json.Marshal(map[string]any{
		"chat_id": t.Chat, "text": text, "disable_web_page_preview": true,
	})
	if err != nil {
		return err
	}
	base := t.BaseURL
	if base == "" {
		base = telegramAPI
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+t.Token+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		return errors.New("telegram: bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	hc := t.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: %s", t.scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		var r struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(b, &r)
		if r.Description == "" {
			r.Description = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("telegram: %d %s", resp.StatusCode, t.scrub(r.Description))
	}
	return nil
}

func (t Telegram) scrub(s string) string {
	if t.Token != "" {
		s = strings.ReplaceAll(s, t.Token, "***")
	}
	return s
}
