package credentials

import (
	"errors"
	"testing"
)

func TestMemoryStore(t *testing.T) {
	s := NewMemory()
	if _, err := s.Get("forgejo-token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get unset = %v, want ErrNotFound", err)
	}
	if err := s.Set("forgejo-token", "v"); err != nil || !s.Has("forgejo-token") {
		t.Fatalf("Set/Has: %v", err)
	}
	for _, bad := range []string{"", "Upper", "a/b", "../x", "a b"} {
		if err := s.Set(bad, "v"); err == nil {
			t.Errorf("Set(%q) accepted", bad)
		}
	}
}
