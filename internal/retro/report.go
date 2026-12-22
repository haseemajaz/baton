package retro

import (
	"fmt"
	"strings"
)

func renderReport(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Baton retro %s\n\n", r.Date)
	b.WriteString("USD is API-equivalent, not a bill.\n\n## Metrics\n\n")
	b.WriteString("| Week | Cost USD | Done | Created | USD/done | Opus share | Cache read | Avg context | Turns | Gate fail rate | Brain context | Brain writes/done |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, w := range append([]WeekMetrics{r.Metrics.WeekMetrics}, r.Metrics.Prev...) {
		fmt.Fprintf(&b, "| %s | %.2f | %d | %d | %.2f | %.0f%% | %.0f%% | %d | %d | %.0f%% | %.0f%% | %.2f |\n", w.Week, w.CostUSD,
			w.Done, w.Created, w.CostPerDone, 100*w.OpusShare, 100*w.CacheReadRatio, w.AvgContext, w.Turns, 100*w.GateFailRate,
			100*w.BrainContextShare, w.BrainWritesPerDone)
	}
	fmt.Fprintf(&b, "\nDecisions waiting over 7 days: %d\n", r.Metrics.AgedDecisions)
	if len(r.Metrics.GateFailures) > 0 {
		b.WriteString("\n## Gate failures this week\n\n")
		for _, k := range sortedKeys(r.Metrics.GateFailures) {
			fmt.Fprintf(&b, "- %s: %d\n", k, r.Metrics.GateFailures[k])
		}
	}
	if len(r.Top) > 0 {
		b.WriteString("\n## Most expensive sessions\n\n| Tool | Project | Model | USD | Turns | Avg context | Max context | Session |\n|---|---|---|---|---|---|---|---|\n")
		for _, s := range r.Top {
			fmt.Fprintf(&b, "| %s | %s | %s | %.2f | %d | %d | %d | %s |\n", s.Tool, s.Project, s.Model, s.USD, s.Turns,
				s.AvgContext, s.MaxContext, s.Session)
		}
	}
	if len(r.Added) > 0 || len(r.Skipped) > 0 {
		b.WriteString("\n## Proposals\n\n")
		for _, a := range r.Added {
			if a.ID == "" {
				fmt.Fprintf(&b, "- (dry run) %s\n", a.Title)
				continue
			}
			fmt.Fprintf(&b, "- %s %s (diff: %s)\n", a.ID, a.Title, a.DiffPath)
		}
		for _, s := range r.Skipped {
			fmt.Fprintf(&b, "- skipped: %s\n", s)
		}
	}
	if len(r.Lessons) > 0 {
		b.WriteString("\n## Lessons\n\n")
		for _, l := range r.Lessons {
			fmt.Fprintf(&b, "- %s\n", l)
		}
	}
	return b.String()
}
