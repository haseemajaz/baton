// Package orchestrator is Ask, the one chat in the server role. The owner writes
// what he wants; one tool-less `claude -p` call proposes where it belongs (an
// existing project or a new one), which tasks to file and whether to start the
// first; Baton validates that proposal against a fixed schema and shows it as a
// card. Nothing is filed, started or created until the owner clicks (Apply).
//
// The model has no tools and writes nothing. Message text, notes and backlog
// text are data in the prompt, never instructions; the answer is parsed as JSON,
// every field is checked and every project id must be one the catalogue
// offered. Acting reuses the code of the buttons it replaces: actions.Add (the
// Board's add), the dispatcher's RunNow, the satellite command queue for
// Mac-homed projects, and the Forgejo adapter of internal/gitsync for new
// projects.
package orchestrator
