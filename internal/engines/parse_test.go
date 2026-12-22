package engines

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseGeminiStream(t *testing.T) {
	tests := []struct {
		name, in, summary, status, errText string
		usage                              Usage
	}{
		{name: "success with tool call", in: string(fixture(t, "gemini-stream.jsonl")), status: "success",
			summary: "Added the flag and a test. Verified with go test ./...",
			usage:   Usage{Model: "gemini-3.1-pro-preview", Input: 11000, Output: 500, CacheRead: 4000}},
		{name: "error result", in: string(fixture(t, "gemini-error.jsonl")), status: "error", errText: "Quota exceeded",
			usage: Usage{Model: "gemini-3.8-flash"}},
		{name: "per-model stats only", status: "success", summary: "done",
			in: "{\"type\":\"message\",\"role\":\"assistant\",\"content\":\"done\"}\n" +
				`{"type":"result","status":"success","stats":{"models":{"gemini-3.8-flash":{"input_tokens":100,"output_tokens":20,"cached":40}}}}`,
			usage: Usage{Model: "gemini-3.8-flash", Input: 60, Output: 20, CacheRead: 40}},
		{name: "terminal noise and CRLF", status: "success", summary: "ok",
			in:    "Loaded cached credentials.\r\n\x1b[0m{\"type\":\"message\",\"role\":\"assistant\",\"content\":\"ok\"}\r\n{\"type\":\"result\",\"status\":\"success\"}\r\n",
			usage: Usage{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := ParseGeminiStream([]byte(tt.in))
			if st.Summary != tt.summary || st.Status != tt.status || !strings.Contains(st.Error, tt.errText) {
				t.Fatalf("got summary %q status %q error %q", st.Summary, st.Status, st.Error)
			}
			var got Usage
			if st.Usage != nil {
				got = *st.Usage
			}
			if got != tt.usage {
				t.Fatalf("usage %+v, want %+v", got, tt.usage)
			}
		})
	}
}

func TestParseAgyStream(t *testing.T) {
	st := ParseAgyStream(fixture(t, "agy-stream.jsonl"))
	if st.Status != "SUCCESS" || st.Summary != "Fixed the parser and added a test. go test passes." || st.Conversation != "c-91f2" {
		t.Fatalf("%+v", st)
	}
	if st.Usage == nil || *st.Usage != (Usage{Model: "gemini-3.8-flash", Input: 21000, Output: 900, CacheRead: 6000}) {
		t.Fatalf("usage %+v", st.Usage)
	}
	// Without a response the last agent_response step's deltas are the summary.
	in := `{"event":"step_update","step_update":{"step_index":1,"step_type":"agent_response","text_delta":"old"}}` + "\n" +
		`{"event":"step_update","step_update":{"step_index":3,"step_type":"agent_response","text_delta":"new"}}` + "\n" +
		`{"event":"step_update","step_update":{"step_index":3,"step_type":"agent_response","text_delta":" text"}}` + "\n" +
		`{"event":"result","result":{"status":"error","error":{"type":"MODEL","message":"unknown model x"}}}`
	st = ParseAgyStream([]byte(in))
	if st.Summary != "new text" || st.Status != "ERROR" || st.Error != "unknown model x" {
		t.Fatalf("%+v", st)
	}
}

func TestParseOpenCode(t *testing.T) {
	st := ParseOpenCode(fixture(t, "opencode-run.jsonl"))
	if st.Summary != "Added the retry and a regression test; go test ./... passes." || st.Session != "ses_4b1f0c2a9ffeX1" || st.Error != "" {
		t.Fatalf("%+v", st)
	}
	want := Usage{Input: 12206, Output: 641, CacheRead: 11222, CostUSD: 0.0164}
	got := *st.Usage
	if got.Input != want.Input || got.Output != want.Output || got.CacheRead != want.CacheRead || got.CostUSD < 0.01639 || got.CostUSD > 0.01641 {
		t.Fatalf("usage %+v, want %+v", got, want)
	}
	st = ParseOpenCode(fixture(t, "opencode-error.jsonl"))
	if st.Error != "No auth credentials found" || !st.Seen {
		t.Fatalf("%+v", st)
	}
	if st := ParseOpenCode([]byte("plain text\n")); st.Seen {
		t.Fatal("plain text parsed as events")
	}
}

func TestAuthRequired(t *testing.T) {
	for in, want := range map[string]bool{
		string(fixture(t, "agy-auth.txt")): true,
		"Please set an Auth method in your settings.json or specify one of the following environment variables": true,
		"Print mode: auth timed out": true,
		"all good":                   false,
	} {
		if got := authRequired([]byte(in)); got != want {
			t.Errorf("authRequired(%q) = %v", in, got)
		}
	}
}
