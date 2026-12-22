# Syncthing notes

One folder between the Mac and the VM, over the tailnet only (no relays, no global
discovery, no NAT traversal, no local discovery; `bootstrap.sh` sets this in the VM's
`config.xml`). The GUI and REST API listen only on the unix socket
`/srv/baton/.config/syncthing/gui.sock` on the VM (agents share its loopback); reach it from
the Mac as `deploy/README.md` step 9 describes (socat over ssh, as user baton).
Baton's syncthing connector uses `url=unix:///srv/baton/.config/syncthing/gui.sock`.

| Folder ID | Mac | VM | Path on the VM |
| --- | --- | --- | --- |
| `vault` | Send & Receive | Send & Receive | `/srv/baton/vault` |

- `vault` carries the Obsidian vault, two-way since 2026-12-19 (T-13: the VM is the primary
  brain because the Mac is not always on). Trashcan versioning, 30 days, with the versions outside
  the vault: Mac `~/Library/Application Support/Syncthing/versions-vault`, VM
  `/srv/baton/syncthing-versions/vault` (bootstrap makes `/srv/baton/syncthing-versions`, 0700
  baton). Phone edits go iCloud -> Mac -> VM, so they reach the VM only while the Mac is on.
- On the VM, Baton and Syncthing (both user `baton`) write the vault directly. Baton follows the
  brain rules: a flock per note in `brain_lock_dir`, atomic replace, never
  `09_Archive/`, and it refuses to write next to a conflict copy. Agents (`baton-agent`) only read it
  (the runner's `ProtectSystem=strict` leaves only `/srv/agent` writable for them).
- On the VM, set the `vault` folder to Ignore Permissions (Advanced), so the Mac's file modes do
  not clear the setgid bit that gives new folders to group `baton-agent`.
- The old `brain-queue` folder (VM brain writes queued for the Mac to apply) is gone. If it is
  still configured, remove it on both sides (GUI, folder, Edit, Remove); bootstrap removes the
  empty `/srv/baton/brain-queue` and keeps one with files in it, closed to agents, for you to check.
- Use `stignore` as `.stignore` in the `vault` folder on both sides.
- Pair by device ID: add the VM's ID on the Mac, the Mac's ID on the VM, and set the device
  address on each side to the other's `tcp://<tailscale-ip>:22000`, never `dynamic`.
- iCloud "Keep Downloaded" must be on for the vault folder, otherwise evicted notes sync as
  empty stubs. Check with `deploy/syncthing/check-keep-downloaded.sh` on the Mac.
- With both sides writing, a note changed on both before they sync leaves a Syncthing conflict
  file (`<name>.sync-conflict-<date>-<time>-<id>.md`) on both sides. It blocks Baton's writes to
  that note until resolved (merge by hand, delete the copy); Baton's vault health lists it.
  The brain MCP server recognises only iCloud's `Name 2.md` copies so far.
