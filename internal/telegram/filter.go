package telegram

// Access says who Baton listens to: one chat and, there, one user.
type Access struct {
	Chat int64
	// User is the user id recorded when the chat was picked; 0 = none recorded.
	User int64
}

// Verdict is what the filter decides about an update.
type Verdict int

// Verdicts.
const (
	// Accept: a message or a button press from the right chat and user.
	Accept Verdict = iota
	// Ignore: from the right chat and user, but nothing Baton acts on (an edited message, a
	// message without text, a forwarded message, a button on a message that is gone). Not counted.
	Ignore
	// Stranger: from another chat or user, or from nobody Baton can identify. Counted, never
	// answered.
	Stranger
)

func (v Verdict) String() string {
	switch v {
	case Accept:
		return "accept"
	case Ignore:
		return "ignore"
	}
	return "stranger"
}

// who reports whether chat and from are the person Baton obeys.
//
//   - the chat must be the configured one;
//   - the sender must be a human (never a bot) and known;
//   - a private chat is the person's own: the sender's id equals the chat id, and equals the recorded
//     user when there is one;
//   - any other chat (a group) is obeyed only with a recorded user, and only for that user.
func (a Access) who(chat Chat, from *User) bool {
	if a.Chat == 0 || chat.ID != a.Chat || from == nil || from.ID == 0 || from.IsBot {
		return false
	}
	if a.User != 0 && from.ID != a.User {
		return false
	}
	if chat.Type == "private" {
		return from.ID == chat.ID
	}
	return a.User != 0
}

// Judge decides what to do with an update. The identity is checked first, on every kind of update,
// so a stranger's edited message or button press is a Stranger like any other.
func (a Access) Judge(u Update) Verdict {
	switch {
	case u.CallbackQuery != nil:
		cb := u.CallbackQuery
		if cb.Message == nil {
			// Without the message the chat cannot be checked: a press whose message Telegram no
			// longer sends is not trusted.
			return Stranger
		}
		if !a.who(cb.Message.Chat, &cb.From) {
			return Stranger
		}
		if cb.ID == "" || cb.Data == "" {
			return Ignore
		}
		return Accept
	case u.Message != nil:
		if !a.who(u.Message.Chat, u.Message.From) {
			return Stranger
		}
		if u.Message.Text == "" || u.Message.Forwarded() {
			// Nothing to act on, or text somebody else wrote and the owner only forwarded: dropped
			// silently like an edit.
			return Ignore
		}
		return Accept
	case u.EditedMessage != nil:
		if !a.who(u.EditedMessage.Chat, u.EditedMessage.From) {
			return Stranger
		}
		return Ignore // an edit does not repeat the command
	}
	return Stranger // no identity at all
}
