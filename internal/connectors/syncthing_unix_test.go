package connectors

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On the VM Syncthing's GUI and REST API listen on a unix socket in a
// baton-only dir (agents share the loopback interface): the connector dials
// it for a unix:// url, with the API key and Host: localhost.
func TestSyncthingOverUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "st") // a short path: unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "gui.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var gotHost, gotKey, gotPath string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotHost, gotKey, gotPath = req.Host, req.Header.Get("X-API-Key"), req.URL.RequestURI()
		_, _ = w.Write([]byte(`{"state":"idle"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cases := []struct {
		name, url, status, detail string
	}{
		{"socket", "unix://" + sock, StatusOK, "folder idle"},
		{"relative path", "unix://gui.sock", StatusFailing, "absolute"},
		{"query", "unix://" + sock + "?x=1", StatusFailing, "absolute"},
		{"missing socket", "unix://" + filepath.Join(dir, "nope.sock"), StatusFailing, "Syncthing API failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _, _, creds := newReg(t)
			_ = creds.Set("syncthing-key", secretVal)
			if err := r.Configure("syncthing", map[string]string{"folder_id": "brain-vault", "url": c.url}); err != nil {
				t.Fatal(err)
			}
			gotHost, gotKey, gotPath = "", "", ""
			s := r.Test(context.Background(), "syncthing")
			if s.Status != c.status || !strings.Contains(s.Detail, c.detail) {
				t.Fatalf("status %q detail %q, want %q containing %q", s.Status, s.Detail, c.status, c.detail)
			}
			if c.status == StatusOK && (gotHost != "localhost" || gotKey != secretVal || gotPath != "/rest/db/status?folder=brain-vault") {
				t.Fatalf("request host %q key set %v path %q", gotHost, gotKey == secretVal, gotPath)
			}
			noSecret(t, "detail", s.Detail)
		})
	}
}
