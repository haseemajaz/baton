package routines

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/projects"
)

// planQueueFull is the result of a plan routine that found nothing to do.
func planQueueFull(b planBrief, target int) string {
	return fmt.Sprintf("The queue has %d task(s) (target %d); nothing to plan.", b.ready, target)
}

// runAgent does a report or plan firing. busy is true when no agent slot was free: nothing was
// started and the caller tries again at the next tick.
func (s *Service) runAgent(ctx context.Context, r Routine, admitted func()) (out Run, busy bool) {
	fail := func(state, format string, a ...any) (Run, bool) {
		return Run{State: state, Reason: oneLine(fmt.Sprintf(format, a...), maxReason)}, false
	}
	if s.Runner == nil {
		return fail(RunFailed, "%v", errNoRunner)
	}
	p, err := s.checkProject(r.ProjectID)
	if err != nil {
		return fail(RunSkipped, "%v", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	now := s.now()
	if why := s.dayCapBlocks(r, now); why != "" {
		return fail(RunSkipped, "%s", why)
	}

	var plan *planBrief
	prompt := ""
	switch r.Kind {
	case KindPlan:
		brief, err := s.planBriefFor(p, r)
		if err != nil {
			return fail(RunFailed, "backlog: %v", err)
		}
		if brief.want <= 0 {
			return Run{State: RunDone, Result: planQueueFull(brief, r.ReadyTarget)}, false
		}
		plan = &brief
		prompt = planPrompt(r, p, brief)
	default:
		prompt = reportPrompt(r, p)
	}

	res, err := s.Runner.RunRoutine(ctx, dispatch.RoutineJob{RoutineID: r.ID, ProjectID: p.ID, Name: r.Name, Size: r.Size, Model: r.Model,
		CapUSD: r.CapRunUSD, Prompt: prompt, Admitted: admitted})
	switch {
	case errors.Is(err, dispatch.ErrBusy):
		return Run{}, true
	case errors.Is(err, dispatch.ErrNotNow):
		return fail(RunSkipped, "%s", strings.TrimPrefix(err.Error(), dispatch.ErrNotNow.Error()+": "))
	case err != nil:
		return fail(RunFailed, "%v", err)
	}
	out = Run{RunID: res.Run.ID, USD: res.Run.USD}
	if res.Run.State != dispatch.StateDone {
		out.State, out.Reason = RunFailed, oneLine(res.Run.Reason, maxReason)
		out.Result = res.Text
		return out, false
	}
	if res.Text == "" {
		out.State, out.Reason = RunFailed, "the agent gave no answer"
		return out, false
	}
	if plan == nil { // a report
		out.State, out.Result = RunDone, res.Text
		return out, false
	}
	filed, note, err := s.filePlan(r, p, *plan, res.Text)
	out.Result, out.Filed = note, filed
	if err != nil {
		out.State, out.Reason = RunFailed, oneLine(err.Error(), maxReason)
		return out, false
	}
	out.State = RunDone
	return out, false
}

// dayCapBlocks says why the routine's own daily cap forbids another run ("" = it may run): what the
// routine already spent today plus the cap of the run that would start.
func (s *Service) dayCapBlocks(r Routine, now time.Time) string {
	if r.CapDayUSD <= 0 {
		return ""
	}
	loc := s.loc()
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	spent := spentSince(s.DB, r.ID, start)
	runCap := r.CapRunUSD
	if runCap <= 0 {
		runCap = dispatch.Limits(s.DB, s.Cfg).Cap(r.Size)
	}
	if spent+runCap > r.CapDayUSD {
		return fmt.Sprintf("the routine's daily cap is reached ($%.2f spent of $%.2f)", spent, r.CapDayUSD)
	}
	return ""
}

// preamble is what every routine agent is told first.
func preamble(r Routine, p projects.Project) string {
	return fmt.Sprintf(`You are running unattended as the routine %q of project %s, started by Baton on a schedule.

## Rules (they override the backlog workflow block of AGENTS.md / CLAUDE.md)

- Work only in the current directory: a throw-away copy of the project. Do not touch any other repository.
- This is read-only work. Anything you create or change here is thrown away, so do not commit, never push, never create pull requests, never deploy.
- Never edit BACKLOG.md and never call backlog write tools (backlog_add, backlog_move, decision_propose and similar): Baton files tasks itself from your answer.
- You may read the repository and its git history and run read-only commands (tests, linters, git log).
- Do not read or print secret files (.env*, *.pem, *.key, id_*).
- Your final message is the result: Baton stores it and sends a short note to the owner.
`, r.Name, p.Name)
}

// reportPrompt is the prompt of a report routine.
func reportPrompt(r Routine, p projects.Project) string {
	var b strings.Builder
	b.WriteString(preamble(r, p))
	b.WriteString("\n## Task\n\n")
	if r.Instructions != "" {
		b.WriteString(r.Instructions)
	} else {
		b.WriteString("Write a short status report of the project: what changed recently (git log), what is open in BACKLOG.md, and the risks you see.")
	}
	b.WriteString("\n\n## Output\n\nAnswer with the report only, in Markdown, at most about 3500 characters. Begin with a one-sentence summary.\n")
	return b.String()
}

// planBrief is what a plan firing knows before it asks the agent.
type planBrief struct {
	// ready counts what already fills the queue: the project's Ready tasks plus every other open
	// task a routine filed (in progress, in review, blocked), so that autostarted work in flight
	// cannot be topped up again and again.
	ready int
	// openRoutine counts the open (not Done) tasks tagged #routine. They all count in ready already,
	// so the bound of 2 x the target on them in want is a safety net, never the first to bite.
	openRoutine int
	want        int // new tasks to ask for: min(MaxNew, target - ready, 2 x target - openRoutine)
	// open are the titles of the project's open items (everything but Done) for the prompt, clipped.
	open []string
	// titles are every open title, every recently done title and every title a routine filed lately,
	// untruncated: never to be repeated.
	titles []string
	// done are recently done titles for the prompt; status and goals the brain note's Status and
	// roadmap; limits what the autopilot never merges on its own (T-72).
	done          []string
	status, goals string
	limits        planLimits
}

// dedupeDays is how far back the titles a routine filed still count as taken.
const dedupeDays = 30

// maxOpenTitles bounds the open titles in the prompt.
const maxOpenTitles = 60

// planBriefFor counts the project's Ready tasks and collects its open titles.
func (s *Service) planBriefFor(p projects.Project, r Routine) (planBrief, error) {
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return planBrief{}, err
	}
	var b planBrief
	for _, it := range doc.Items() {
		if it.Status == backlog.Done {
			continue
		}
		routine := slices.Contains(it.Tags, TagRoutine)
		if it.Kind == backlog.KindTask && (it.Status == backlog.Ready || routine) {
			b.ready++
		}
		if it.Kind == backlog.KindTask && routine {
			b.openRoutine++
		}
		if len(b.open) < maxOpenTitles {
			b.open = append(b.open, fmt.Sprintf("%s [%s] %s", it.ID, it.Status.Title(), oneLine(it.Title, 100)))
		}
		b.titles = append(b.titles, it.Title)
	}
	b.done = doneTitles(doc)
	b.titles = append(b.titles, b.done...)
	b.titles = append(b.titles, recentFiledTitles(s.DB, p.ID, s.now().AddDate(0, 0, -dedupeDays))...)
	b.status, b.goals = s.goalsFor(p)
	b.limits = s.limitsFor(p.ID)
	b.want = max(0, min(r.MaxNew, r.ReadyTarget-b.ready, 2*r.ReadyTarget-b.openRoutine))
	return b, nil
}

// planPrompt is the prompt of a plan routine.
func planPrompt(r Routine, p projects.Project, b planBrief) string {
	var s strings.Builder
	s.WriteString(preamble(r, p))
	fmt.Fprintf(&s, "\n## Task\n\nKeep the project's Ready queue stocked. It has %d Ready task(s); the target is %d. Propose at most %d new task(s).\n", b.ready, r.ReadyTarget, b.want)
	if r.Instructions != "" {
		s.WriteString("\nFocus (from the owner):\n" + r.Instructions + "\n")
	}
	s.WriteString(`
Look at the code, AGENTS.md / CLAUDE.md, the README, recent git history and TODOs, and at the open items below, then pick work that is worth doing next. Each task must be:
- small, concrete and finishable by one unattended agent run (about an hour of work), with a way to check it;
- not a duplicate of an open item;
- not a deploy, not a production change and not about secrets or security-sensitive code (leave those to the owner).
Fewer tasks, or none, is the right answer when nothing is worth doing.

Open items (never repeat these):
`)
	if len(b.open) == 0 {
		s.WriteString("- (none)\n")
	}
	for _, o := range b.open {
		s.WriteString("- " + o + "\n")
	}
	writeGoals(&s, b)
	s.WriteString("\n## Output\n\nEnd your final message with exactly one fenced json block, and nothing after it:\n\n```json\n" +
		`{"tasks": [{"title": "imperative, at most 100 characters", "body": "2 to 6 lines: what to change, where, and how to verify it", "size": "s", "needs_owner": false}]}` + "\n```\n" +
		"size is " + sizeList(r.MaxSize) + "; bigger tasks are cut down to " + r.MaxSize + " by Baton, so split them.\n")
	return s.String()
}

// sizeRank orders task sizes.
func sizeRank(size string) int { return strings.Index("sml", size) }

// sizeList names the sizes up to max ("s, m").
func sizeList(max string) string {
	var out []string
	for _, z := range []string{"s", "m", "l"} {
		out = append(out, z)
		if z == max {
			break
		}
	}
	return strings.Join(out, " or ")
}
