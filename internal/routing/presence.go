package routing

import (
	"slices"
	"sync"
	"time"
)

// Presence implements engines.Creds over a credential store and a login
// lister, caching answers for TTL: the dispatcher asks on every tick, and a
// Keychain or runner lookup per question would be slow. It learns only
// whether something exists, never a value.
type Presence struct {
	// Stored reports a stored credential (credentials.Store.Has).
	Stored func(name string) bool
	// Logins lists the interactive logins present (Mac: the engines' own
	// files and agy's status; VM: the runner's stored logins).
	Logins func() []string
	TTL    time.Duration
	Now    func() time.Time

	mu     sync.Mutex
	creds  map[string]cached
	logins cached
	names  []string
}

type cached struct {
	ok bool
	at time.Time
}

func (p *Presence) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Presence) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return time.Minute
}

// Has implements engines.Creds.
func (p *Presence) Has(name string) bool {
	if p.Stored == nil {
		return false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.creds[name]; ok && now.Sub(c.at) < p.ttl() {
		return c.ok
	}
	ok := p.Stored(name)
	if p.creds == nil {
		p.creds = map[string]cached{}
	}
	p.creds[name] = cached{ok: ok, at: now}
	return ok
}

// Login implements engines.Creds.
func (p *Presence) Login(name string) bool {
	if p.Logins == nil {
		return false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.logins.at.IsZero() || now.Sub(p.logins.at) >= p.ttl() {
		p.names, p.logins = p.Logins(), cached{ok: true, at: now}
	}
	return slices.Contains(p.names, name)
}

// Forget drops the cache (after a connector changed).
func (p *Presence) Forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creds, p.logins, p.names = nil, cached{}, nil
}
