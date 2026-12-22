package runner

import (
	"slices"
	"testing"
)

// A mountinfo of the runner unit with the vault allowlist (T-74): a read-only tmpfs over the vault,
// the readable folders bound read-only, the digests inaccessible.
const allowlistMountinfo = `22 1 252:1 / / ro,relatime shared:1 - ext4 /dev/sda1 rw
90 22 0:60 / /srv/baton/vault ro,nosuid,nodev,relatime - tmpfs tmpfs ro,mode=755
91 90 252:1 /srv/baton/vault/02_Projects /srv/baton/vault/02_Projects ro,relatime - ext4 /dev/sda1 rw
92 90 252:1 /srv/baton/vault/06_Knowledge /srv/baton/vault/06_Knowledge ro,relatime - ext4 /dev/sda1 rw
93 92 0:24 /systemd/inaccessible/dir /srv/baton/vault/06_Knowledge/Digests ro,nosuid,nodev,noexec - tmpfs tmpfs rw
94 22 0:61 / /tmp rw,nosuid,nodev - tmpfs tmpfs rw
95 22 0:62 / /srv/other\040vault ro - tmpfs tmpfs ro
`

func TestVaultAllowlists(t *testing.T) {
	for _, tc := range []struct {
		name, info string
		want       []string
	}{
		{"allowlist in place", allowlistMountinfo, []string{"vault-allowlist:/srv/baton/vault"}},
		{"no tmpfs over the vault (old unit)", "22 1 252:1 / / ro - ext4 /dev/sda1 rw\n", nil},
		{"tmpfs writable", "90 22 0:60 / /srv/baton/vault rw - tmpfs tmpfs rw\n93 90 0:24 / /srv/baton/vault/06_Knowledge/Digests ro - tmpfs tmpfs rw\n", nil},
		{"digests not masked", "90 22 0:60 / /srv/baton/vault ro - tmpfs tmpfs ro\n91 90 252:1 / /srv/baton/vault/06_Knowledge ro - ext4 /dev/sda1 rw\n", nil},
		{"garbage", "nonsense\n\n1 2 3\n", nil},
		{"a writable bind", "90 22 0:60 / /srv/baton/vault ro - tmpfs tmpfs ro\n" +
			"91 90 252:1 /x /srv/baton/vault/02_Projects rw,relatime - ext4 /dev/sda1 rw\n" +
			"93 90 0:24 / /srv/baton/vault/06_Knowledge/Digests ro - tmpfs tmpfs rw\n", nil},
		{"writable mount stacked over a read-only bind", allowlistMountinfo +
			"96 91 252:1 /x /srv/baton/vault/02_Projects rw,relatime - ext4 /dev/sda1 rw\n", nil},
		{"writable tmpfs stacked over the root", allowlistMountinfo + "97 90 0:63 / /srv/baton/vault rw - tmpfs tmpfs rw\n", nil},
		{"a stray archive bind", allowlistMountinfo +
			"98 90 252:1 /srv/baton/vault/09_Archive /srv/baton/vault/09_Archive ro,relatime - ext4 /dev/sda1 rw\n", nil},
		{"a mount nested in a readable folder", allowlistMountinfo +
			"99 91 252:1 /y /srv/baton/vault/02_Projects/X ro - ext4 /dev/sda1 rw\n", nil},
		{"read-only stacked over a writable bind", "90 22 0:60 / /srv/baton/vault ro - tmpfs tmpfs ro\n" +
			"91 90 252:1 /x /srv/baton/vault/02_Projects rw - ext4 /dev/sda1 rw\n" +
			"92 91 252:1 /x /srv/baton/vault/02_Projects ro - ext4 /dev/sda1 rw\n" +
			"93 90 0:24 / /srv/baton/vault/06_Knowledge/Digests ro - tmpfs tmpfs rw\n", []string{"vault-allowlist:/srv/baton/vault"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := vaultAllowlists(tc.info); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
