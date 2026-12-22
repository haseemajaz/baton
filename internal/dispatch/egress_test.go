package dispatch

import (
	"context"
	"strings"
	"testing"

	"baton/internal/projects"
)

type fakeGrantor struct {
	grants   []bool
	released int
}

func (g *fakeGrantor) Grant(addr string, web bool) (string, func()) {
	g.grants = append(g.grants, web)
	u := "http://" + addr
	if web {
		u = "http://run:tok@" + addr
	}
	return u, func() { g.released++ }
}

// T-56: with egress on, every remote run carries the proxy and, unless the project opted in, the
// instruction to withhold the web tools; the grant ends with the run; a runner without the feature
// is refused before anything starts.
func TestRemoteRunCarriesEgressAndWebPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		optIn    bool
		features []string
		wantWeb  bool
		wantErr  string
	}{
		{"default: no web", false, []string{FeatureEgress}, false, ""},
		{"project opted in", true, []string{FeatureEgress}, true, ""},
		{"runner without the feature", false, nil, false, "egress proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			fr := &featureRemote{fakeRemote: newFakeRemote(t), features: tc.features}
			d := f.remoteDispatcher(fr.fakeRemote)
			d.Remote = fr
			g := &fakeGrantor{}
			d.Egress, d.EgressAddr = g, "127.0.0.1:7422"
			if tc.optIn {
				if err := SetAgentWeb(f.db, p.ID, true, "alex@example.invalid", day); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if tc.wantErr != "" {
				run, _ := GetRun(f.db, p.ID, "T-1")
				if len(fr.reqs) != 0 || !strings.Contains(run.Reason, tc.wantErr) {
					t.Fatalf("%d requests, reason %q", len(fr.reqs), run.Reason)
				}
				return
			}
			req := fr.reqs[0]
			wantURL := "http://127.0.0.1:7422"
			if tc.wantWeb {
				wantURL = "http://run:tok@127.0.0.1:7422"
			}
			if req.EgressProxy != wantURL || req.DenyWeb == tc.wantWeb {
				t.Fatalf("proxy %q deny_web %v", req.EgressProxy, req.DenyWeb)
			}
			if len(g.grants) != 1 || g.grants[0] != tc.wantWeb || g.released != 1 {
				t.Fatalf("grants %v released %d", g.grants, g.released)
			}
		})
	}
}

// The emergency switch ([egress] enabled = false) takes the proxy away, not the web policy: a project that
// did not opt in still gets WebFetch and WebSearch withheld.
func TestWebPolicyHoldsWithEgressOff(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
	fr := &featureRemote{fakeRemote: newFakeRemote(t), features: []string{FeatureEgress}}
	d := f.remoteDispatcher(fr.fakeRemote)
	d.Remote = fr
	d.Egress = nil
	p, _ := projects.Get(f.db, "alpha")
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 1 || !fr.reqs[0].DenyWeb || fr.reqs[0].EgressProxy != "" {
		t.Fatalf("requests %+v", fr.reqs)
	}
}

func TestAgentWebDefaultsToOffAndFailsClosed(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	if AgentWebAllowed(f.db, p.ID) {
		t.Fatal("default must be off")
	}
	if err := SetAgentWeb(f.db, p.ID, true, "m", day); err != nil || !AgentWebAllowed(f.db, p.ID) {
		t.Fatalf("opt in: %v", err)
	}
	if err := SetAgentWeb(f.db, p.ID, false, "m", day); err != nil || AgentWebAllowed(f.db, p.ID) {
		t.Fatalf("opt out: %v", err)
	}
	if _, err := f.db.Exec(`ALTER TABLE project_agent_web RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	if AgentWebAllowed(f.db, p.ID) {
		t.Fatal("an unreadable table must read as off")
	}
}
