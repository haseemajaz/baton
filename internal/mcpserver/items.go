package mcpserver

import "baton/internal/backlog"

// NewTaskItem validates a task the way backlog_add does (one-line title, priority 0-3, size s/m/l or
// none) and returns it in Ready; tags and owner are the caller's. The agent tools (internal/agenttools)
// file with it.
func NewTaskItem(title, body, size string, priority int) (backlog.Item, error) {
	return newTask(addArgs{Title: title, Body: body, Size: size, Priority: priority}, "") // no owner: the caller sets it
}

// NewDecisionItem validates a decision the way decision_propose does and returns it in Needs decision
// with its Context, lettered Options and Recommendation notes.
func NewDecisionItem(title, context string, options []string, recommendation string, priority int) (backlog.Item, error) {
	return newDecision(proposeArgs{Title: title, Context: context, Options: options, Recommendation: recommendation, Priority: priority})
}

// StripOptionLetter removes a leading option letter ("(a) ", "a) ", "a. ") the way decision_propose does.
func StripOptionLetter(o string) string { return stripLetter(o) }
