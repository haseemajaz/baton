package alerts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Throttle limits how often one key may send a notification, across processes, with
// a small JSON file (key -> unix time of the last send). It is for the case where the
// database cannot record an alert: with the recorded state gone, a 5-minute timer
// would otherwise send the same message every 5 minutes. When the file cannot be
// written either (a full disk), the notification is sent: silence is worse.
type Throttle struct {
	Path  string
	Every time.Duration
	Now   func() time.Time

	mu sync.Mutex
}

// Allow reports whether key may send now, and if so remembers that it did.
func (t *Throttle) Allow(key string) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.Now != nil {
		now = t.Now()
	}
	last := map[string]int64{}
	if b, err := os.ReadFile(t.Path); err == nil {
		if json.Unmarshal(b, &last) != nil {
			last = map[string]int64{} // a damaged file throttles nothing
		}
	}
	if ts, ok := last[key]; ok && now.Sub(time.Unix(ts, 0)) < t.Every {
		return false
	}
	for k, ts := range last {
		if now.Sub(time.Unix(ts, 0)) >= t.Every {
			delete(last, k)
		}
	}
	last[key] = now.Unix()
	if b, err := json.Marshal(last); err == nil {
		tmp := t.Path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			if os.Rename(tmp, t.Path) != nil {
				_ = os.Remove(tmp)
			}
		}
	}
	return true
}

// DefaultThrottlePath is where the throttle file lives: in the data dir, which the
// alert and health units can always write (their ReadWritePaths).
func DefaultThrottlePath(dataDir string) string { return filepath.Join(dataDir, "alert-throttle.json") }
