package runner

import (
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// FeatureVaultAllowlist prefixes the vault root the runner's mount namespace masks (T-74): Baton points
// an agent at a vault file only when the runner reports its own vault root this way.
const FeatureVaultAllowlist = "vault-allowlist:"

// liveFeatures are Features plus what the runner's mounts show: every process the runner starts shares
// its mount namespace, so /proc/self/mountinfo is what agents see.
func liveFeatures() []string {
	out := slices.Clone(Features)
	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		out = append(out, vaultAllowlists(string(b))...)
	}
	return out
}

// allowedUnder are the mounts the unit puts under the vault root: the three folders bound back read-only
// and the digests mask on the bound know-how.
var (
	vaultBinds  = []string{"02_Projects", "04_Methodology", "06_Knowledge"}
	vaultDigest = "06_Knowledge/Digests"
)

// vaultAllowlists reads a mountinfo and reports each vault allowlist in place, judged by the top mount
// at each path (the last line for it: a later mount hides an earlier one): a read-only tmpfs at the
// root; under it nothing but the three folders, each read-only, and the digests mask, which must be
// there. Any other mount under the root, or a writable bind, means no allowlist. A folder that is not
// bound only means agents read less.
func vaultAllowlists(info string) []string {
	type mount struct{ ro, tmpfs bool }
	top := map[string]mount{}
	for _, line := range strings.Split(info, "\n") {
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if sep < 6 || sep+1 >= len(f) {
			continue
		}
		top[unescapeMount(f[4])] = mount{ro: slices.Contains(strings.Split(f[5], ","), "ro"), tmpfs: f[sep+1] == "tmpfs"}
	}
	var out []string
	for root, m := range top {
		if root == "/" || !m.ro || !m.tmpfs {
			continue
		}
		if _, ok := top[path.Join(root, vaultDigest)]; !ok {
			continue
		}
		clean := true
		for mp, sub := range top {
			rel, under := strings.CutPrefix(mp, root+"/")
			switch {
			case !under:
			case rel == vaultDigest:
			case slices.Contains(vaultBinds, rel):
				clean = clean && sub.ro
			default:
				clean = false // a mount the unit does not make: a folder exposed some other way
			}
		}
		if clean {
			out = append(out, FeatureVaultAllowlist+root)
		}
	}
	slices.Sort(out)
	return out
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space and so on).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
