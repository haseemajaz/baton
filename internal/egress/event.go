package egress

import "strings"

// EventKind is the kind of the event a denied host leaves (see Proxy.OnDenied).
const EventKind = "egress"

const (
	deniedPrefix = "an agent's connection to "
	deniedSuffix = " was denied (not on the egress allowlist; [egress] allow in config.toml)"
)

// DeniedText is the event text for a denied host. Stored events are read back by it (DeniedHost), so a
// change of the wording loses the history.
func DeniedText(host string) string { return deniedPrefix + host + deniedSuffix }

// DeniedHost is the host of an event text DeniedText made.
func DeniedHost(text string) string {
	return strings.TrimSuffix(strings.TrimPrefix(text, deniedPrefix), deniedSuffix)
}
