package satellite

import (
	"strconv"
	"time"

	"baton/internal/settings"
	"baton/internal/state"
)

// Settings keys of the Mac's link to the server (satellite role).
const (
	keyLinkOK     = "sat_link_ok_at"
	keyLinkFailed = "sat_link_failed_at"
	keyLinkError  = "sat_link_error"
)

// LinkStatus is the Mac's view of its connection to the server.
type LinkStatus struct {
	// Connected is true when the last request was answered (any answer
	// below 500 counts: the server is there).
	Connected bool
	LastOK    time.Time // zero = never
	LastFail  time.Time // zero = never
	Error     string    // why the last failure failed
}

// linkRefresh is how often an unchanged link state is written again, so the
// UI's "connected · 40 s ago" stays roughly current without a settings
// write on every request.
const linkRefresh = time.Minute

// linkMemo is the link state the Client wrote last.
type linkMemo struct {
	known     bool
	reachable bool
	detail    string
	written   time.Time
}

// link records the outcome of a request: reachable when the server
// answered (a refusal included); network errors and 5xx are not. It writes
// the settings table only when the state (or the error) changes, or once
// per linkRefresh while it stays the same. Errors writing the status are
// ignored: it is only shown in the UI.
func (c *Client) link(reachable bool, detail string) {
	now := c.now()
	c.linkMu.Lock()
	defer c.linkMu.Unlock()
	m := c.lastLink
	if m.known && m.reachable == reachable && m.detail == detail && now.Sub(m.written) < linkRefresh {
		return
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	if reachable {
		_ = settings.Set(c.DB, keyLinkOK, ts)
	} else {
		_ = settings.Set(c.DB, keyLinkFailed, ts)
		_ = settings.Set(c.DB, keyLinkError, detail)
	}
	c.lastLink = linkMemo{known: true, reachable: reachable, detail: detail, written: now}
}

// Link returns the Mac's link status. The link is connected when the last
// success is newer than the last failure.
func Link(db *state.DB) LinkStatus {
	read := func(k string) time.Time {
		n, err := strconv.ParseInt(settings.Get(db, k, ""), 10, 64)
		if err != nil || n <= 0 {
			return time.Time{}
		}
		return time.Unix(n, 0)
	}
	st := LinkStatus{LastOK: read(keyLinkOK), LastFail: read(keyLinkFailed), Error: settings.Get(db, keyLinkError, "")}
	st.Connected = !st.LastOK.IsZero() && !st.LastOK.Before(st.LastFail)
	return st
}
