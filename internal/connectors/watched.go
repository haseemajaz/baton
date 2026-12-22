package connectors

import (
	"fmt"
	"slices"
	"strings"
)

// watchedSettings are the plain settings that redirect where Baton's alerts
// or backups go. Changing one is a security event like a secret change:
// ConfigureAs sends an alert and records the old and new value (neither is
// a secret) in the audit log.
var watchedSettings = map[string][]string{
	"telegram": {"chat_id", "user_id"},
	"backup":   {"dir"},
}

// ConfigureAs is Configure for a named person (the browser identity, or the
// CLI). Every change is audited by key; a change of a watched setting also
// gets an audit entry with its old and new value and an alert. The Telegram
// chat is the alert channel itself, so that alert goes out before the
// change, to the old chat.
func (r *Registry) ConfigureAs(name string, cfg map[string]string, who string) error {
	k, ok := resolve(name)
	if !ok {
		return fmt.Errorf("%w %q", ErrUnknown, name)
	}
	before, err := r.effectiveNow(name)
	if err != nil {
		return err
	}
	var watched []string
	for _, key := range watchedSettings[k.name] {
		if v, set := cfg[key]; set && strings.TrimSpace(v) != before[key] {
			watched = append(watched, key)
		}
	}
	early := k.name == "telegram" && len(watched) > 0
	if early {
		r.alert("Connector setting changing", fmt.Sprintf("%s: %s is being changed by %s; alerts go to the new chat from now on. If that was not you, sign out everywhere.", name, strings.Join(watched, ", "), who))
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

// effectiveNow is the connector's current effective config.
func (r *Registry) effectiveNow(name string) (map[string]string, error) {
	rw, err := r.load(name)
	if err != nil {
		return nil, err
	}
	return r.effective(name, rw.cfg), nil
}
