package runner

import (
	"bytes"
	"errors"
	"strings"
	"syscall"
	"testing"
)

func TestCapsDropped(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		ok           bool
	}{
		{"dropped, permitted kept", "CapInh:\t0000000000000000\nCapPrm:\t00000000000000c0\nCapEff:\t00000000000000c0\nCapAmb:\t0000000000000000\n", true},
		{"ambient left", "CapInh:\t0000000000000000\nCapAmb:\t00000000000000c0\n", false},
		{"inheritable left", "CapInh:\t0000000000000080\nCapAmb:\t0000000000000000\n", false},
		{"no capability lines", "Name:\tbaton\n", false},
	} {
		if err := capsDropped([]byte(tc.status)); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}
}

func TestCheckFeaturesListsThem(t *testing.T) {
	var out bytes.Buffer
	err := CheckFeatures(&out)
	if errors.Is(err, syscall.ENOTSUP) {
		t.Skip("a cgo build (go test -race) cannot change every thread's capabilities; CI also runs this test with CGO_ENABLED=0, as releases are built")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"drop-inheritable-caps", "agent-credential", "runner-helper"} {
		if !strings.Contains(out.String(), f) {
			t.Fatalf("output %q lacks %s", out.String(), f)
		}
	}
}
