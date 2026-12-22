package satellite

import (
	"context"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/usage"
)

// Every "is this a work project" decision follows the configured policy, not an equality with one name:
// with work_profile_name set, that profile; without it, every profile but "private" (fail closed).
func TestWorkDecisionsFollowThePolicy(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		profile string
		work    bool
	}{
		{"owner's name", config.Config{WorkProfileName: "yonder"}, "yonder", true},
		{"another name", config.Config{WorkProfileName: "acme"}, "acme", true},
		{"another name leaves other profiles alone", config.Config{WorkProfileName: "acme"}, "contractor", false},
		{"private is never work", config.Config{WorkProfileName: "acme"}, "private", false},
		{"no name: a second non-private profile is work", config.Config{}, "contractor", true},
		{"no name: the default name is work", config.Config{}, "work", true},
		{"no name: private is open", config.Config{}, "private", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			p := addProject(t, db, "shop", tc.profile)
			// uploads: only a work project has them
			err := SetUpload(db, tc.cfg, p, true)
			if (err == nil) != tc.work {
				t.Errorf("SetUpload err = %v, work = %v", err, tc.work)
			}
			// totals: only work projects send day totals
			totals, err := BuildTotals(db, tc.cfg, time.Now(), usage.SeedPrices())
			if err != nil || (len(totals) == 1) != tc.work {
				t.Errorf("BuildTotals = %d, %v, work = %v", len(totals), err, tc.work)
			}
			// a home move: a work project never moves
			pv, err := (&Mover{Cfg: tc.cfg, DB: db, Exec: newFakeExec(t, "main\n").run}).Preview(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			refused := strings.Contains(strings.Join(pv.Refusals, "|"), "stay on this machine")
			if refused != tc.work {
				t.Errorf("Preview refusals %v, work = %v", pv.Refusals, tc.work)
			}
			// the exporter marks the project payload
			sink := &recSink{}
			x := &Exporter{DB: db, Cfg: tc.cfg, Sink: sink, Now: time.Now, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
			if tc.work {
				if err := SetUpload(db, tc.cfg, p, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := x.Export(); err != nil {
				t.Fatal(err)
			}
			var sent *BatchItem
			for i := range sink.items {
				if sink.items[i].Kind == KindProject {
					sent = &sink.items[i]
				}
			}
			if sent == nil {
				t.Fatal("no project payload")
			}
			if got := strings.Contains(string(sent.Payload), `"work":true`); got != tc.work {
				t.Errorf("payload %s: work flag %v, want %v", sent.Payload, got, tc.work)
			}
		})
	}
}

// The satellite's own policy travels with its projects: a server whose config does not know the profile
// (a different or missing work_profile_name) still hides a work project with uploads off.
func TestServerHidesWhatTheSatelliteCallsWork(t *testing.T) {
	e := newServerEnv(t)
	put := func(kind, payload string) {
		t.Helper()
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := StoreBatchItem(tx, "acme", e.device, BatchItem{Kind: kind, Payload: []byte(payload)}, e.now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// "ledger" is a work project of the Mac's ("contractor" is not the server's work profile "acme");
	// "garden" is a private one.
	put(KindProject, `{"project_id":"ledger","name":"ledger","profile":"contractor","upload":false,"work":true}`)
	put(KindItem, `{"project_id":"ledger","id":"T-1","title":"Secret ledger task","status":"Ready"}`)
	put(KindProject, `{"project_id":"garden","name":"garden","profile":"private","upload":false}`)
	put(KindItem, `{"project_id":"garden","id":"T-1","title":"Plant beans","status":"Ready"}`)
	cfg := config.Config{WorkProfileName: "acme"}
	list, err := MacProjects(e.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range list {
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "garden" {
		t.Fatalf("listed %v, want only garden", names)
	}
	// Without the flag a profile the server does not call work stays visible (that is the old rule).
	put(KindProject, `{"project_id":"ledger","name":"ledger","profile":"contractor","upload":false}`)
	list, _ = MacProjects(e.db, cfg)
	if len(list) != 2 {
		t.Fatalf("without the flag listed %d", len(list))
	}
}

// The Mac's own "work" flag is folded into the profile once, on the server: whatever the Mac calls the
// profile, a project it says is work carries the server's work profile name, so every consumer that asks
// the server's policy (Telegram catalogue, informer, adopt guard, UI) gets the same answer.
func TestMacWorkFlagBecomesTheServersWorkProfile(t *testing.T) {
	for _, tc := range []struct{ server, mac string }{{"yonder", "acme"}, {"acme", "yonder"}} {
		t.Run(tc.server+" server, "+tc.mac+" Mac", func(t *testing.T) {
			e := newServerEnv(t)
			put := func(payload string) {
				t.Helper()
				tx, err := e.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if err := StoreBatchItem(tx, tc.server, e.device, BatchItem{Kind: KindProject, Payload: []byte(payload)}, e.now); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			put(`{"project_id":"ledger","name":"ledger","profile":"` + tc.mac + `","upload":true,"work":true}`)
			put(`{"project_id":"garden","name":"garden","profile":"private","upload":true}`)
			cfg := config.Config{WorkProfileName: tc.server}
			list, err := MacProjects(e.db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, p := range list {
				got[p.Name] = p.Profile
				if p.Name == "ledger" && !cfg.IsWork(p.Profile) {
					t.Errorf("a project the Mac calls work has the profile %q, which the server does not call work", p.Profile)
				}
			}
			if got["ledger"] != tc.server || got["garden"] != "private" {
				t.Errorf("profiles = %v", got)
			}
			one, err := GetMacProject(e.db, cfg, MacProjectID(e.device, "ledger"))
			if err != nil || one.Profile != tc.server {
				t.Errorf("GetMacProject = %q, %v", one.Profile, err)
			}
		})
	}
}
