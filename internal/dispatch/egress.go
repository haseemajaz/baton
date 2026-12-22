package dispatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"baton/internal/state"
)

// EgressGrantor hands a run its way to the network (the allowlisting proxy, internal/egress): the
// proxy URL for the agent's environment and a release that ends the grant. web asks for the open
// public-web variant (a project that opted into WebFetch and WebSearch). nil = no egress control
// (local and satellite roles, or the emergency switch off).
type EgressGrantor interface {
	Grant(addr string, web bool) (proxyURL string, release func())
}

// AgentWebAllowed reports whether a project's unattended runs may use WebFetch and WebSearch
// (default no). It fails closed: a database error reads as not allowed.
func AgentWebAllowed(db *state.DB, projectID string) bool {
	var allowed int
	if err := db.QueryRow(`SELECT allowed FROM project_agent_web WHERE project_id = ?`, projectID).Scan(&allowed); err != nil {
		return false
	}
	return allowed == 1
}

// SetAgentWeb records the owner's choice for a project; who is audited by the caller.
func SetAgentWeb(db *state.DB, projectID string, allowed bool, who string, now time.Time) error {
	v := 0
	if allowed {
		v = 1
	}
	_, err := db.Exec(`INSERT INTO project_agent_web(project_id, allowed, set_by, set_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET allowed = excluded.allowed, set_by = excluded.set_by, set_at = excluded.set_at`,
		projectID, v, who, now.Unix())
	return err
}

// errRunnerNoEgress refuses a run on a runner that would not put the proxy in the agent's environment.
var errRunnerNoEgress = errors.New("runner: this baton-runner does not support the egress proxy (deploy the same Baton version to both)")

// withEgress adds the egress proxy and the web policy to a run's request. release must be called
// when the run is over. A runner that cannot honour them is an error: with the unit denying
// direct egress the run could do nothing, and DenyWeb must not be silently ignored.
func (d *Dispatcher) withEgress(ctx context.Context, req RemoteRequest) (RemoteRequest, func(), error) {
	if !remoteSupports(ctx, d.Remote, FeatureEgress) {
		// The web policy travels with the same feature: a runner without it would ignore DenyWeb.
		return req, func() {}, errRunnerNoEgress
	}
	web := false
	if !req.NoTools {
		var pid string
		if err := d.DB.QueryRow(`SELECT project_id FROM runs WHERE id = ?`, req.RunID).Scan(&pid); err == nil {
			web = AgentWebAllowed(d.DB, pid)
		}
	}
	// The web policy does not depend on the proxy: with [egress] enabled = false (the emergency switch)
	// WebFetch and WebSearch stay withheld from every project that did not opt in.
	req.DenyWeb = !web
	if d.Egress == nil {
		return req, func() {}, nil
	}
	proxyURL, release := d.Egress.Grant(d.EgressAddr, web)
	req.EgressProxy = proxyURL
	if proxyURL == "" {
		return req, release, fmt.Errorf("egress: no proxy address")
	}
	return req, release, nil
}
