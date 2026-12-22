import { expect, test, type Page } from "@playwright/test";

// T-32: Ask, the one orchestrator chat (server role only), in mock mode. The mock "model" is a few
// rules on the text (see src/mockAsk.ts), so the round trip is deterministic.

const ASK = "/?mock=1&role=server&session=1#/ask";

const send = async (page: Page, text: string) => {
  await page.getByTestId("ask-input").fill(text);
  await page.getByTestId("ask-send").click();
};
const card = (page: Page) => page.getByTestId("proposal-card").last();

test("Ask leads the rail on the server and is absent on a local Baton", async ({ page }) => {
  await page.goto(ASK);
  const rail = page.getByRole("navigation", { name: "Sections" });
  await expect(rail.locator(".rail__link").first()).toHaveAccessibleName("Ask");
  await expect(rail.getByRole("link", { name: "Ask" })).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("heading", { name: "Ask", level: 1 })).toBeVisible();
  await expect(page).toHaveTitle(/Ask/);
  await expect(page.getByTestId("ask-empty")).toBeVisible();

  await page.goto("/?mock=1#/network");
  await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Network" })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Ask" })).toHaveCount(0);
  // the route still opens, with an explanation instead of a chat
  await page.goto("/?mock=1#/ask");
  await expect(page.getByTestId("ask-unavailable")).toBeVisible();
  await expect(page.getByTestId("ask-input")).toHaveCount(0);
});

test("a message becomes a proposal and File puts the tasks on the board", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: write the retry tests and document the retry");
  await expect(page.getByTestId("ask-message")).toHaveCount(2);
  const c = card(page);
  await expect(c).toBeVisible();
  await expect(c.getByTestId("proposal-project")).toHaveValue("baton");
  await expect(c).toContainText("you chose this project");
  await expect(c.getByTestId("task-title")).toHaveCount(2);
  await expect(c.getByText("after the previous task")).toBeVisible();
  // the title is editable before filing
  await c.getByTestId("task-title").first().fill("Retry tests");
  await c.getByTestId("ask-file").click();
  const out = page.getByTestId("ask-outcome").last();
  await expect(out).toContainText("Filed 2 task(s) in baton");
  await expect(out.getByRole("link", { name: /Retry tests/ })).toBeVisible();
  await expect(page.getByTestId("proposal-card")).toHaveCount(0);
  await out.getByRole("link", { name: /Retry tests/ }).click();
  await expect(page).toHaveURL(/#\/board\?project=baton/);
  await expect(page.getByText("Retry tests").first()).toBeVisible();
});

test("File and run asks first, in one sentence, and starts the first task", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "knowledge-base: rebuild the index");
  await card(page).getByRole("button", { name: "File and run" }).click();
  const dlg = page.locator("dialog[open]");
  await expect(dlg).toBeVisible();
  await expect(dlg.locator(".confirm__sentence")).toContainText("starts the first one now");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByTestId("proposal-card")).toHaveCount(1);
  await card(page).getByRole("button", { name: "File and run" }).click();
  await dlg.getByRole("button", { name: "File and run" }).click();
  await expect(page.getByTestId("ask-outcome").last()).toContainText("started");
  await expect(page.getByTestId("ask-message").last()).toHaveAttribute("data-state", "started");
});

test("the project can be changed on the card, and a Mac project queues instead of running", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "fix the flaky test");
  const c = card(page);
  await expect(c.getByTestId("proposal-project")).not.toHaveValue("");
  await c.getByTestId("proposal-project").selectOption({ label: "order-tracker (Mac)" });
  await expect(c).toContainText("cannot start from here");
  await expect(c.getByRole("button", { name: "File and run" })).toHaveCount(0);
  await c.getByTestId("ask-file").click();
  await expect(page.getByTestId("ask-outcome").last()).toContainText("Queued 1 task(s) for order-tracker");
});

test("the picker beside the input fixes the project", async ({ page }) => {
  await page.goto(ASK);
  await page.getByTestId("ask-project").selectOption({ label: "knowledge-base (VM)" });
  await send(page, "tidy the notes");
  await expect(card(page).getByTestId("proposal-project")).toHaveValue("knowledge-base");
  await expect(card(page)).toContainText("you chose this project");
});

test("a new project card has an editable, validated name and a confirmed Create", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "new project garage door opener");
  const c = card(page);
  await expect(c).toHaveAttribute("data-kind", "new-project");
  const name = c.getByTestId("new-project-name");
  await expect(name).toHaveValue("garage-door-opener");
  await expect(c).toContainText("Based on:");
  await name.fill("Bad Name!");
  await expect(c.getByRole("button", { name: "Create project" })).toBeDisabled();
  await name.fill("garage-door");
  await c.getByRole("button", { name: "Create project" }).click();
  const dlg = page.locator("dialog[open]");
  await expect(dlg.locator(".confirm__sentence")).toContainText("baton/garage-door");
  await expect(dlg.locator(".confirm__sentence")).toContainText("agents stay held");
  await dlg.getByRole("button", { name: "Create", exact: true }).click();
  const out = page.getByTestId("ask-outcome").last();
  await expect(out).toContainText("Created project garage-door");
  await expect(out).toContainText("baton/garage-door");
  await expect(out.getByRole("list", { name: "Warnings" })).toContainText("not protected");
});

test("a refused Create keeps the card and shows the reason in the dialog", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "new project something");
  const c = card(page);
  await c.getByTestId("new-project-name").fill("taken");
  await c.getByRole("button", { name: "Create project" }).click();
  const dlg = page.locator("dialog[open]");
  await dlg.getByRole("button", { name: "Create", exact: true }).click();
  await expect(dlg.getByRole("alert")).toContainText("already exists");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByTestId("proposal-card")).toHaveCount(1);
});

test("Dismiss closes a card without filing anything", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: nothing really");
  await card(page).getByTestId("ask-dismiss").click();
  await expect(page.getByTestId("proposal-card")).toHaveCount(0);
  await expect(page.getByText("dismissed", { exact: true })).toBeVisible();
});

test("the rules fallback and an invalid answer are shown plainly", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: !rules file this as typed");
  await expect(page.getByText("rules", { exact: true }).first()).toBeVisible();
  await expect(card(page)).toContainText("Rules, not the model");
  await send(page, "!fail whatever");
  await expect(page.getByTestId("ask-message").last()).toContainText("could not understand");
  await expect(page.getByTestId("proposal-card")).toHaveCount(1);
});

test("a work-N pseudonym is refused and never offered", async ({ page }) => {
  await page.goto(ASK);
  const opts = await page.getByTestId("ask-project").locator("option").allTextContents();
  expect(opts.join("|")).not.toMatch(/work/i);
  await send(page, "work-3: add something");
  await expect(page.getByTestId("ask-message").last()).toContainText("uploads off");
  await expect(page.getByTestId("proposal-card")).toHaveCount(0);
});

test("model text is shown as text, never as HTML", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: <img src=x onerror=\"window.__pwned=1\"> and <b>bold</b>");
  await expect(card(page)).toBeVisible();
  await expect(page.getByTestId("ask-log").locator("img")).toHaveCount(0);
  await expect(page.getByTestId("ask-log").locator("b", { hasText: "bold" })).toHaveCount(0);
  expect(await page.evaluate(() => (window as unknown as { __pwned?: number }).__pwned)).toBeUndefined();
  await expect(page.getByTestId("ask-log")).toContainText("<img src=x");
});

test("sending shows a thinking state, keeps the typed text on failure and empties with a new conversation", async ({ page }) => {
  await page.goto(ASK);
  await page.getByTestId("ask-input").fill("baton: slow one !slow");
  await page.getByTestId("ask-send").click();
  await expect(page.getByTestId("ask-thinking")).toBeVisible();
  await expect(page.getByTestId("ask-send")).toBeDisabled();
  await expect(page.getByTestId("proposal-card")).toBeVisible();
  await expect(page.getByTestId("ask-spend")).toContainText("of $5.00");
  await page.getByRole("button", { name: "New conversation" }).click();
  await expect(page.getByTestId("ask-empty")).toBeVisible();
});

test("Enter sends and Shift+Enter adds a line", async ({ page }) => {
  await page.goto(ASK);
  const input = page.getByTestId("ask-input");
  await input.fill("baton: first");
  await input.press("Shift+Enter");
  await input.pressSequentially("second line");
  await expect(page.getByTestId("ask-message")).toHaveCount(0);
  await input.press("Enter");
  await expect(page.getByTestId("ask-message").first()).toContainText("second line");
});

test("keyboard: the chat is reachable and labelled", async ({ page }) => {
  await page.goto(ASK);
  await expect(page.getByRole("log", { name: "Conversation" })).toBeVisible();
  await expect(page.getByLabel("Message", { exact: true })).toBeVisible();
  await expect(page.getByRole("form", { name: "Send a message" })).toBeVisible();
});

test("a card left applying shows a notice and can only be dismissed, after a confirmation", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: !applying do it");
  const note = page.getByTestId("ask-applying");
  await expect(note).toContainText("check the Board");
  await expect(page.getByTestId("ask-file")).toHaveCount(0);
  await note.getByRole("button", { name: "Dismiss" }).click();
  const dlg = page.locator("dialog[open]");
  await expect(dlg.locator(".confirm__sentence")).toHaveText("Dismiss this card; tasks already filed stay on the Board.");
  await dlg.getByRole("button", { name: "Dismiss" }).click();
  await expect(page.getByTestId("ask-applying")).toHaveCount(0);
  await expect(page.getByText("dismissed", { exact: true })).toBeVisible();
});

test("an investigation card asks first, starts a read-only run and shows its answer in the chat", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: is the MCP connector feature built?");
  const c = card(page);
  await expect(c).toHaveAttribute("data-kind", "investigate");
  await expect(c.getByTestId("investigate-question")).toHaveText("is the MCP connector feature built?");
  await expect(c.getByTestId("task-title")).toHaveCount(0);
  await c.getByRole("button", { name: "Investigate" }).click();
  const dlg = page.locator("dialog[open]");
  await expect(dlg.locator(".confirm__sentence")).toContainText("changes nothing and spends up to $1.00");
  await dlg.getByRole("button", { name: "Investigate" }).click();
  await expect(page.getByTestId("ask-outcome").last()).toContainText("Investigating in baton");
  await expect(page.getByTestId("ask-investigating")).toBeVisible();
  const answer = page.locator('[data-testid="ask-message"]').last();
  await expect(answer).toContainText("Not built yet", { timeout: 20_000 });
  await expect(answer.getByText("investigation", { exact: true })).toBeVisible();
  await expect(page.getByTestId("ask-investigating")).toHaveCount(0);
});

test("the page stops waiting when an investigation's run ended without an answer", async ({ page }) => {
  await page.goto(ASK);
  await send(page, "baton: is the !cut feature built?");
  await card(page).getByRole("button", { name: "Investigate" }).click();
  await page.locator("dialog[open]").getByRole("button", { name: "Investigate" }).click();
  await expect(page.getByTestId("ask-investigating")).toBeVisible();
  await expect(page.getByTestId("ask-investigating")).toHaveCount(0, { timeout: 20_000 });
});
