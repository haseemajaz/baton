package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/events"
	"baton/internal/notify"
	"baton/internal/state"
)

func init() {
	register("notify", "send a one-off message to the owner (Telegram and the other notification channels in the server role) --message TEXT|- (stdin); raises no alert", cmdNotify)
}

const (
	// maxNotifyRunes is the longest text `baton notify` accepts.
	maxNotifyRunes = 500 // the Telegram sender delivers 500 characters; longer is refused, never cut silently
	// notifyEventRunes is how much of the text the "notify" event keeps.
	notifyEventRunes = 80
	// maxNotifyErrRunes bounds the send error printed.
	maxNotifyErrRunes = 300
)

// notifyWiring is what a send needs from the host; tests replace it.
type notifyWiring struct {
	// Send delivers the text. It is the sender `baton alert` uses.
	Send notify.Sender
	// DB records the event; nil when the database cannot be opened.
	DB *state.DB
	// Secrets are scrubbed from a printed error (the bot token).
	Secrets []string
	// Close releases what the wiring opened (may be nil).
	Close func()
}

// cmdNotify sends one message to the owner through the sender `baton alert` uses (chat from
// the telegram connector or server.telegram_chat, token from the credentials store). It
// records a "notify" event and nothing else: no alert, so no health strip entry.
func cmdNotify(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	msg := fs.String("message", "", `text to send (required; "-" reads it from stdin)`)
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return 2
	}
	return runNotify(*msg, os.Stdin, realNotifyWiring, out)
}

func realNotifyWiring() (notifyWiring, error) {
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return notifyWiring{}, err
	}
	creds := credentials.Default(cfg)
	var w notifyWiring
	if tok, err := creds.Get("telegram-token"); err == nil {
		w.Secrets = []string{tok}
	}
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "baton notify: database unavailable, sending without an event:", notifyScrub(err, w.Secrets))
		w.Send = directSender(cfg, creds, nil)
		return w, nil
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	w.DB = db
	w.Send = alertSender(&env{cfg: cfg, db: db}, log)
	w.Close = func() { _ = db.Close() }
	return w, nil
}

// notifyText returns the validated text, or an error saying why it is refused. "-" reads stdin.
func notifyText(msg string, stdin io.Reader) (string, error) {
	if msg == "-" {
		b, err := io.ReadAll(io.LimitReader(stdin, 4*maxNotifyRunes+1))
		if err != nil {
			return "", fmt.Errorf("cannot read stdin: %w", err)
		}
		msg = string(b)
	}
	text := strings.TrimSpace(msg)
	switch {
	case text == "":
		return "", fmt.Errorf("--message TEXT is required (or - for stdin)")
	case !utf8.ValidString(text):
		return "", fmt.Errorf("the text is not valid UTF-8")
	case utf8.RuneCountInString(text) > maxNotifyRunes:
		return "", fmt.Errorf("the text is longer than %d characters", maxNotifyRunes)
	case strings.IndexFunc(text, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }) >= 0:
		return "", fmt.Errorf("the text holds a control character (only newlines are allowed)")
	}
	return text, nil
}

// runNotify validates the text (msg, or stdin for "-"), then sends it and records the
// event. Exit 0 sent, 1 send failed, 2 bad input. The wiring is opened only for valid input.
func runNotify(msg string, stdin io.Reader, wire func() (notifyWiring, error), out io.Writer) int {
	text, err := notifyText(msg, stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "baton notify:", err)
		return 2
	}
	w, err := wire()
	if err != nil {
		return fail(err)
	}
	if w.Close != nil {
		defer w.Close()
	}
	// No title: the message is the text alone.
	if err := w.Send.Send("", text); err != nil {
		fmt.Fprintln(os.Stderr, "baton notify: not sent:", notifyScrub(err, w.Secrets))
		return 1
	}
	if w.DB != nil {
		snippet := strings.Join(strings.Fields(text), " ")
		if r := []rune(snippet); len(r) > notifyEventRunes {
			snippet = string(r[:notifyEventRunes])
		}
		if err := events.Record(w.DB, "notify", "", snippet); err != nil {
			fmt.Fprintln(os.Stderr, "baton notify: sent, but the event was not recorded:", notifyScrub(err, w.Secrets))
		}
	}
	fmt.Fprintln(out, "sent")
	return 0
}

// notifyScrub flattens an error to one short line without any secret.
func notifyScrub(err error, secrets []string) string {
	s := err.Error()
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxNotifyErrRunes {
		s = string(r[:maxNotifyErrRunes-1]) + "…"
	}
	return s
}
