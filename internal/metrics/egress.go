package metrics

import (
	"context"
	"fmt"
	"time"

	"baton/internal/egress"
	"baton/internal/state"
)

// maxHosts is how many refused hosts are listed.
const maxHosts = 20

// DeniedHost is a host the agents' egress proxy refused. The proxy writes one event per host at most once
// per egress.DeniedEventEvery, so Times counts those events, not single connections.
type DeniedHost struct {
	Host  string `json:"host"`
	Times int    `json:"times"`
	Last  string `json:"last"`
}

// DeniedHosts lists the hosts refused most often in w, from the events table (which the weekly prune
// shortens to retention.event_days).
func DeniedHosts(ctx context.Context, db *state.DB, w Window) ([]DeniedHost, error) {
	rows, err := db.QueryContext(ctx, `SELECT text, count(*), max(ts) FROM events
		WHERE kind = ? AND ts >= ? AND ts <= ? AND text LIKE ? GROUP BY text ORDER BY 2 DESC, 3 DESC, 1 LIMIT ?`,
		egress.EventKind, w.From.Unix(), w.To.Unix(), egress.DeniedText("%"), maxHosts)
	if err != nil {
		return nil, fmt.Errorf("metrics: denied hosts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []DeniedHost{}
	for rows.Next() {
		var text string
		var h DeniedHost
		var last int64
		if err := rows.Scan(&text, &h.Times, &last); err != nil {
			return nil, fmt.Errorf("metrics: denied hosts: %w", err)
		}
		h.Host, h.Last = egress.DeniedHost(text), time.Unix(last, 0).UTC().Format(time.RFC3339)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metrics: denied hosts: %w", err)
	}
	return out, nil
}
