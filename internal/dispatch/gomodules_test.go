package dispatch

import (
	"context"
	"errors"
	"testing"

	"baton/internal/checkrun"
	"baton/internal/projects"
)

type fakeModules struct{ got []string }

func (f *fakeModules) Fill(_ context.Context, repo, sha string) (int, error) {
	f.got = append(f.got, repo+"@"+sha)
	return 0, errors.New("no network")
}

// T-106: modules are fetched for the reviewed base commit, never for what an agent's branch names, and a
// failed download does not stop the run.
func TestGoModulesFetchedForTheBaseCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  RemoteRequest
		want string
	}{
		{"task run", RemoteRequest{Repo: "/r/a", StartSHA: "agent", Gate: checkrun.Inputs{Base: "base"}}, "/r/a@base"},
		{"routine run", RemoteRequest{Repo: "/r/a", StartSHA: "main", ReportOnly: true}, "/r/a@main"},
		{"task run without a known base", RemoteRequest{Repo: "/r/a", StartSHA: "agent"}, ""},
		{"run without tools", RemoteRequest{Repo: "/r/a", StartSHA: "main", ReportOnly: true, NoTools: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeModules{}
			fr := newFakeRemote(t)
			d := &Dispatcher{GoModules: f, Remote: &featureRemote{fakeRemote: fr, features: []string{FeatureEgress}}}
			d.fillGoModules(context.Background(), tc.req)
			got := ""
			if len(f.got) > 0 {
				got = f.got[0]
			}
			if got != tc.want || len(f.got) > 1 {
				t.Fatalf("fetched %v, want %q", f.got, tc.want)
			}
		})
	}
	(&Dispatcher{}).fillGoModules(context.Background(), RemoteRequest{ReportOnly: true, StartSHA: "x"}) // none set: no panic
}

func TestRemoteRunFetchesModulesAndGoesOnWithoutThem(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	start := git(t, p.Path, "rev-parse", "HEAD")
	m := &fakeModules{}
	d := &Dispatcher{DB: f.db, Cfg: f.cfg, GoModules: m, Remote: &featureRemote{fakeRemote: newFakeRemote(t), features: []string{FeatureEgress}}}
	_, _, _, called := d.callRemote(context.Background(), RemoteRequest{RunID: "r-1-ab", Repo: p.Path, Branch: "baton/routine-x", StartSHA: start, ReportOnly: true, Tool: ToolCodex})
	if len(m.got) != 1 || !called {
		t.Fatalf("fetched %v, runner called %v", m.got, called)
	}
}
