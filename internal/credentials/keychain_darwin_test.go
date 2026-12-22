//go:build darwin

package credentials

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type exit44 struct{}

func (exit44) Error() string { return "exit status 44" }
func (exit44) ExitCode() int { return 44 }

type call struct {
	stdin string
	argv  []string
}

// fakeSecurity records calls and emulates add/find-generic-password.
type fakeSecurity struct {
	calls []call
	items map[string]string
}

func (f *fakeSecurity) run(_ context.Context, stdin, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{stdin, append([]string{name}, args...)})
	if f.items == nil {
		f.items = map[string]string{}
	}
	switch {
	case len(args) > 0 && args[0] == "-i":
		// minimal parse of: add-generic-password -U -s "svc" -a "name" -w "value"
		line := strings.TrimSuffix(stdin, "\n")
		i := strings.Index(line, `-a "`)
		acct := line[i+4 : i+4+strings.Index(line[i+4:], `"`)]
		j := strings.Index(line, `-w "`)
		val := strings.TrimSuffix(line[j+4:], `"`)
		val = strings.ReplaceAll(strings.ReplaceAll(val, `\"`, `"`), `\\`, `\`)
		f.items[acct] = val
		return nil, nil
	case args[0] == "find-generic-password":
		for i, a := range args {
			if a == "-a" {
				if v, ok := f.items[args[i+1]]; ok {
					return []byte(v + "\n"), nil
				}
			}
		}
		return nil, exit44{}
	}
	return nil, errors.New("unexpected")
}

func TestKeychainNeverUsesArgv(t *testing.T) {
	secret := `s3cr3t "quoted" \ value`
	f := &fakeSecurity{}
	s := KeychainWith("baton", f.run)
	if _, err := s.Get("claude"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get unset = %v, want ErrNotFound", err)
	}
	if err := s.Set("claude", secret); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get("claude"); err != nil || v != secret {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if !s.Has("claude") || s.Has("other") {
		t.Error("Has wrong")
	}
	sawWrite := false
	for _, c := range f.calls {
		for _, a := range c.argv {
			if strings.Contains(a, "s3cr3t") {
				t.Fatalf("secret in argv: %q", c.argv)
			}
		}
		if len(c.argv) > 1 && c.argv[1] == "-i" {
			sawWrite = true
			if !strings.HasPrefix(c.stdin, "add-generic-password -U -s \"baton\" -a \"claude\" -w ") {
				t.Errorf("stdin command = %q", c.stdin)
			}
			if !strings.Contains(c.stdin, "s3cr3t") || !strings.HasSuffix(c.stdin, "\n") {
				t.Errorf("secret must go through stdin: %q", c.stdin)
			}
		}
	}
	if !sawWrite {
		t.Error("no security -i call")
	}
}

func TestKeychainRefusesControlChars(t *testing.T) {
	f := &fakeSecurity{}
	s := KeychainWith("baton", f.run)
	for _, v := range []string{"a\nb", "a\rb", "a\x00b", "a\tb"} {
		if err := s.Set("claude", v); err == nil {
			t.Errorf("Set(%q) accepted", v)
		}
	}
	if len(f.calls) != 0 {
		t.Error("security must not run for a refused value")
	}
}

func TestKeychainWriteErrorHasNoSecret(t *testing.T) {
	run := func(context.Context, string, string, ...string) ([]byte, error) {
		return []byte("add-generic-password ... -w topsecret"), errors.New("exit status 1")
	}
	err := KeychainWith("baton", run).Set("claude", "topsecret")
	if err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("err = %v", err)
	}
}
