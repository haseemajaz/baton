package satellite

import (
	"testing"
)

func TestParseMacProjectID(t *testing.T) {
	tests := []struct {
		id, device, local string
		ok                bool
	}{
		{"d-0123abcd.shop-1", "d-0123abcd", "shop-1", true},
		{"d-0123abcd.work-3", "d-0123abcd", "work-3", true},
		{"shop-1", "", "", false},
		{"d-0123abcd.", "", "", false},
		{"d-XYZ.shop", "", "", false},
		{"d-0123abcd.../etc", "", "", false},
		{"d-0123abcd.a.b", "", "", false},
	}
	for _, tt := range tests {
		d, l, ok := ParseMacProjectID(tt.id)
		if ok != tt.ok || d != tt.device || l != tt.local {
			t.Errorf("%q = %q %q %v", tt.id, d, l, ok)
		}
	}
}

func TestCommandState(t *testing.T) {
	tests := []struct {
		acked  int64
		result string
		want   string
	}{
		{0, "", CommandQueued},
		{5, "T-1 moved to In progress", CommandApplied},
		{5, "ok", CommandApplied},
		{5, "error: item is gone", CommandFailed},
		{5, "refused: uploads are off", CommandFailed},
		{5, "expired: not applied (older than 7 days)", CommandFailed},
		{5, ResultInterrupted, CommandFailed},
	}
	for _, tt := range tests {
		if got := commandState(tt.acked, tt.result); got != tt.want {
			t.Errorf("%d %q = %s, want %s", tt.acked, tt.result, got, tt.want)
		}
	}
}

// Dispatch commands are device-wide; any other kind needs a project of the device.
func TestCreateDispatchCommand(t *testing.T) {
	e := newServerEnv(t)
	if _, err := e.srv.CreateCommand(e.device, e.device+"/", CmdDispatch, CommandPayload{Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.CreateCommand(e.device, e.device+"/x", CmdDispatch, CommandPayload{Action: "pause"}); err == nil {
		t.Fatal("dispatch command with a project key accepted")
	}
	if _, err := e.srv.CreateCommand(e.device, e.device+"/", CmdRun, CommandPayload{Item: "T-1"}); err == nil {
		t.Fatal("run command without a project accepted")
	}
	cmds, err := Commands(e.db, e.device, e.device+"/", 10)
	if err != nil || len(cmds) != 1 || cmds[0].State != CommandQueued || cmds[0].Payload.Action != "pause" {
		t.Fatalf("commands = %+v, %v", cmds, err)
	}
}
