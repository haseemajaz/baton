package telegram

import "testing"

func TestJudge(t *testing.T) {
	private := Access{Chat: 4242}              // a private chat, no user recorded
	privUser := Access{Chat: 4242, User: 4242} // the same with the user recorded
	group := Access{Chat: -1001, User: 77}
	groupNoUser := Access{Chat: -1001}

	m := func(chat int64, typ string, from int64, bot bool, text string) *Message {
		return &Message{MessageID: 1, From: &User{ID: from, IsBot: bot}, Chat: Chat{ID: chat, Type: typ}, Text: text}
	}
	tests := []struct {
		name string
		a    Access
		u    Update
		want Verdict
	}{
		{"private, right chat", private, Update{Message: m(4242, "private", 4242, false, "hi")}, Accept},
		{"private, user recorded", privUser, Update{Message: m(4242, "private", 4242, false, "hi")}, Accept},
		{"wrong chat", private, Update{Message: m(999, "private", 999, false, "hi")}, Stranger},
		{"right chat id, sender is someone else (private chat spoof)", private, Update{Message: m(4242, "private", 555, false, "hi")}, Stranger},
		{"user recorded but another user", privUser, Update{Message: m(4242, "private", 555, false, "hi")}, Stranger},
		{"a bot sender", private, Update{Message: m(4242, "private", 4242, true, "hi")}, Stranger},
		{"no sender", private, Update{Message: &Message{Chat: Chat{ID: 4242, Type: "private"}, Text: "hi"}}, Stranger},
		{"group, right user", group, Update{Message: m(-1001, "supergroup", 77, false, "hi")}, Accept},
		{"group, other member", group, Update{Message: m(-1001, "supergroup", 78, false, "hi")}, Stranger},
		{"group, other group, right user", group, Update{Message: m(-1002, "supergroup", 77, false, "hi")}, Stranger},
		{"group without a recorded user is never obeyed", groupNoUser, Update{Message: m(-1001, "group", 77, false, "hi")}, Stranger},
		{"nothing configured", Access{}, Update{Message: m(0, "private", 1, false, "hi")}, Stranger},
		{"message without text", private, Update{Message: m(4242, "private", 4242, false, "")}, Ignore},
		{"forwarded message from the right party", private, Update{Message: fwd(m(4242, "private", 4242, false, "/add x: y"))}, Ignore},
		{"forwarded (older API) from the right party", private, Update{Message: &Message{From: &User{ID: 4242}, Chat: Chat{ID: 4242, Type: "private"}, Text: "hi", ForwardDate: 1}}, Ignore},
		{"forwarded message from a stranger", private, Update{Message: fwd(m(999, "private", 999, false, "hi"))}, Stranger},
		{"edited message from the right party", private, Update{EditedMessage: m(4242, "private", 4242, false, "/add x: y")}, Ignore},
		{"edited message from a stranger", private, Update{EditedMessage: m(999, "private", 999, false, "hi")}, Stranger},
		{"callback from the right chat", private, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 4242}, Data: "f:1", Message: m(4242, "private", 0, false, "")}}, Accept},
		{"callback from another chat", private, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 999}, Data: "f:1", Message: m(999, "private", 0, false, "")}}, Stranger},
		{"callback by another user in the right group", group, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 78}, Data: "f:1", Message: m(-1001, "group", 0, false, "")}}, Stranger},
		{"callback pressed by a stranger on a message in the right chat", private, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 999}, Data: "f:1", Message: m(4242, "private", 0, false, "")}}, Stranger},
		{"callback without its message", private, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 4242}, Data: "f:1"}}, Stranger},
		{"callback without data", private, Update{CallbackQuery: &Callback{ID: "1", From: User{ID: 4242}, Message: m(4242, "private", 0, false, "")}}, Ignore},
		{"an empty update", private, Update{UpdateID: 5}, Stranger},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Judge(tc.u); got != tc.want {
				t.Fatalf("Judge = %v, want %v", got, tc.want)
			}
		})
	}
}

func fwd(m *Message) *Message {
	m.ForwardOrigin = []byte(`{"type":"user"}`)
	return m
}
