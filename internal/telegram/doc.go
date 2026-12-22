// Package telegram is Baton's two-way Telegram chat (server role). A long-poll loop (getUpdates,
// never a webhook, nothing exposed) reads what the owner writes to the bot; a message goes through the
// orchestrator with its own cheap model and comes back as a short answer or a proposal with inline
// buttons; /add files a task directly; and an informer tells him when a run is ready, blocked or
// failed, a decision waits or a Mac command finished.
//
// Who may talk: only the configured chat and, in a group, only the user recorded when the chat was
// picked (Access.Judge). Everything else is ignored, counted and never answered. Nothing from here
// starts work by itself: tasks are filed #held and only the owner's browser session presses Run, unless
// he turned on "Tasks from Telegram may start on their own" in the browser (a passkey session, an
// alert on Telegram): that switch is authority given in advance, and a task for a project whose
// agents are allowed is then filed without #held and the dispatcher starts it within its caps
// (never #security or #prod). There are no tools, no decisions, no merges and no project creation:
// for those the reply links to the card in the browser.
// The bot token reaches only the request URL and is scrubbed from every error and log line.
package telegram
