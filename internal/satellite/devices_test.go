package satellite

import "testing"

func TestValidDeviceName(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"  mac  ", "mac", true},
		{"MacBook Air", "MacBook Air", true},
		{"", "", false},
		{"a\nb", "", false},
		{"a\x00b", "", false},   // control characters would break config.toml
		{"a\x1bb", "", false},   // escape sequences
		{"a\u0085b", "", false}, // NEL
		{string(make([]byte, 65)), "", false},
	} {
		got, err := validDeviceName(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("validDeviceName(%q) = %q, %v", tc.in, got, err)
		}
	}
}
