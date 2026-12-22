package connectors

import (
	"fmt"
	"slices"
	"strings"

	"baton/internal/credentials"
)

// watchedSettings are the plain settings that redirect where Baton's alerts
// or backups go. Changing one is a security event like a secret change:
// ConfigureAs sends an alert and records the old and new value (neither is
// a secret) in the audit log.
var watchedSettings = map[string][]string{
	"telegram": {"chat_id", "user_id"},
	"backup":   {"dir"},
	"matrix":   {"homeserver", "room_id"},
}

// ConfigureAs is Configure for a named person (the browser identity, or the
// CLI). Every change is audited by key; a change of a watched setting also
// gets an audit entry with its old and new value and an alert. A
// notification channel is itself where alerts go, so that alert goes out
// before the change, to the old place. A new Matrix homeserver never gets
// the token stored for the old one: the token is removed.
func (r *Registry) ConfigureAs(name string, cfg map[string]string, who string) error {
	k, ok := resolve(name)
	if !ok {
		return fmt.Errorf("%w %q", ErrUnknown, name)
	}
	before, err := r.effectiveNow(name)
	if err != nil {
		return err
	}
	if err := r.checkConfigure(name, cfg); err != nil {
		return err // before the alert, and before a token is removed
	}
	var watched []string
	for _, key := range watchedSettings[k.name] {
		if v, set := cfg[key]; set && !sameSetting(key, strings.TrimSpace(v), before[key]) {
			watched = append(watched, key)
		}
	}
	early := isNotifyChannel(k.name) && len(watched) > 0
	if early {
		r.alert("Connector setting changing", fmt.Sprintf("%s: %s is being changed by %s; its alerts go to the new place from now on. If that was not you, sign out everywhere.", name, strings.Join(watched, ", "), who))
	}
	// Without an old homeserver the token was never sent anywhere and may stay.
	if k.name == "matrix" && slices.Contains(watched, "homeserver") && before["homeserver"] != "" && r.Creds != nil {
		had := r.Creds.Has(k.secret) // false also for one that cannot be read now: it is removed all the same
		if _, err := credentials.Remove(r.Creds, k.secret); err != nil {
			return fmt.Errorf("the access token of the old homeserver could not be removed, nothing was changed: %w", err)
		}
		if had {
			r.markUntested(name, k, "homeserver changed; paste the access token again")
			r.audit(fmt.Sprintf("connector %s: secret %s removed because the homeserver was changed by %s", name, k.secret, who))
		}
	}
	if err := r.Configure(name, cfg); err != nil {
		return err
	}
	after, err := r.effectiveNow(name)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(cfg))
	for key := range cfg {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	r.audit(fmt.Sprintf("connector %s: settings %s changed by %s", name, strings.Join(keys, ", "), who))
	var changed []string
	for _, key := range watched {
		if before[key] == after[key] {
			continue
		}
		changed = append(changed, fmt.Sprintf("%s %q -> %q", key, before[key], after[key]))
		r.audit(fmt.Sprintf("connector %s: %s changed from %q to %q by %s", name, key, before[key], after[key], who))
	}
	if len(changed) > 0 && !early {
		r.alert("Connector setting changed", fmt.Sprintf("%s: %s changed by %s. If that was not you, sign out everywhere and set it back.", name, strings.Join(changed, ", "), who))
	}
	return nil
}

// sameSetting reports that a new value says the same as the old one: a homeserver with and without a
// trailing slash is one address.
func sameSetting(key, a, b string) bool {
	if key == "homeserver" && a != "" && b != "" {
		x, errx := baseURL(a)
		y, erry := baseURL(b)
		return errx == nil && erry == nil && x == y
	}
	return a == b
}

// effectiveNow is the connector's current effective config.
func (r *Registry) effectiveNow(name string) (map[string]string, error) {
	rw, err := r.load(name)
	if err != nil {
		return nil, err
	}
	return r.effective(name, rw.cfg), nil
}
