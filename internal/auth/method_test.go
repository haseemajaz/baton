package auth

import "testing"

// The middleware puts the session's login method into the identity; only a
// passkey sign-in counts as one (connector writes need it).
func TestSessionLoginMethod(t *testing.T) {
	s := newStack(t)
	cases := []struct {
		name    string
		session func() string
		want    string
	}{
		{"totp login", func() string { return s.login(t) }, MethodTOTP},
		{"passkey session", func() string {
			v, err := s.st.NewSessionVia("Safari", MethodPasskey)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}, MethodPasskey},
		{"recovery session", func() string {
			v, _ := s.st.NewSessionVia("Safari", MethodRecovery)
			return v
		}, MethodRecovery},
		{"session from before the column", func() string {
			v, _ := s.st.NewSession("Safari")
			return v
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.do(t, "GET", "/api/test/method", "", s.userToken(t), tc.session())
			if rec.Code != 200 || rec.Body.String() != tc.want {
				t.Fatalf("method = %d %q, want %q", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}
