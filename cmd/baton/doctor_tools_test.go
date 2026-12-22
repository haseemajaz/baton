package main

import (
	"slices"
	"testing"
)

func TestDoctorToolProbes(t *testing.T) {
	tests := []struct {
		tool string
		want bool
	}{
		{"gitleaks", true},
		{"golangci-lint", true},
		{"pip-audit", true},
		// The gate runs govulncheck through `go run`, so it is never "not installed".
		{"govulncheck", false},
	}
	for _, tt := range tests {
		if got := slices.Contains(doctorTools, tt.tool); got != tt.want {
			t.Errorf("doctorTools contains %q = %v, want %v", tt.tool, got, tt.want)
		}
	}
}
