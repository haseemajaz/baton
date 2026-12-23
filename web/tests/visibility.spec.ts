import { expect, test } from "@playwright/test";

// Where agents run, the Mac connection, spending limits, plan limits and the Mac's projects on the
// server (2026-12-19), in mock mode. `role=server` is the VM; `sat=1` is the Mac's own UI.

const SERVER = "/?mock=1&role=server&session=1";

test("top bar shows the Mac and the VM agent runner (server)", async ({ page }) => {
  await page.goto(`${SERVER}#/agents`);
  const links = page.getByTestId("links");
  await expect(links.getByTestId("link").filter({ hasText: "Mac:" })).toContainText(/online, seen \d+ s ago/);
  await expect(links.getByTestId("link").filter({ hasText: "VM agent runner:" })).toContainText("on");
  const health = page.getByRole("list", { name: "System health" });
  await expect(health.getByText("VM agent runner")).toBeVisible();
});

test("an offline Mac says since when, and actions on its projects wait", async ({ page }) => {
  await page.goto(`${SERVER}&macoffline=1#/board?project=d-1.order-tracker`);
  await expect(page.getByTestId("links").getByTestId("link").filter({ hasText: "Mac:" })).toContainText(/offline since/);
  await expect(page.getByTestId("mac-online")).toContainText("Mac is offline: actions wait until it is back");
  const card = page.getByRole("article", { name: /T-1 Parse DHL tracking webhook on Mac/ });
  await card.getByRole("button", { name: /Run T-1 now/ }).click();
  await expect(card.getByTestId("command-state")).toContainText("waits for Mac");
});

test("the Mac's own UI shows the server link", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/agents");
  await expect(page.getByTestId("links").getByTestId("link").filter({ hasText: "Server:" })).toContainText("connected");
  await page.goto("/?mock=1&sat=1&unreachable=1#/agents");
  await expect(page.getByTestId("links").getByTestId("link").filter({ hasText: "Server:" })).toContainText("unreachable");
});

test("local role shows no links and no where badges", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  await expect(page.getByTestId("agent-card").first()).toBeVisible();
  await expect(page.getByTestId("links")).toHaveCount(0);
  await expect(page.getByTestId("where")).toHaveCount(0);
});

test("runs and sessions say where they run", async ({ page }) => {
  await page.goto(`${SERVER}#/agents`);
  const cards = page.getByTestId("agent-card");
  await expect(cards.first()).toBeVisible();
  // a dispatched run runs on the VM; a Mac session's source badge names the device
  await expect(cards.filter({ hasText: "dispatched run" }).first().getByTestId("where")).toHaveText(/VM/);
  await expect(cards.getByTestId("agent-source").filter({ hasText: "Mac" }).first()).toBeVisible();
  await expect(page.getByLabel("Running agent runs").getByTestId("where").first()).toHaveText(/VM/);

  await page.goto(`${SERVER}#/board`);
  await expect(page.getByTestId("run-where").first()).toHaveText(/VM/);

  await page.goto(`${SERVER}#/timeline`);
  await expect(page.getByTestId("timeline-run").filter({ hasText: "Mac" }).first()).toBeVisible();
});

test("the server lists the Mac's projects, totals-only ones without titles", async ({ page }) => {
  await page.goto(`${SERVER}#/board`);
  await expect(page.getByRole("article", { name: /D-1 Which carrier API first\? on Mac/ })).toBeVisible();

  await page.goto(`${SERVER}#/board?project=d-1.work-3`);
  await expect(page.getByTestId("totals-only")).toContainText("only totals reach the server");
  await expect(page.getByTestId("totals-only")).toContainText("2 ready");
});

test("a decision on a Mac item is queued, then applied", async ({ page }) => {
  await page.goto(`${SERVER}#/network`);
  const needs = page.getByRole("main").getByRole("list", { name: "Open decisions" });
  const card = needs.getByRole("article", { name: /order-tracker D-1/ });
  await page.getByRole("button", { name: /Show all \d+ decisions/ }).click();
  await card.getByRole("button", { name: /Which carrier API first/ }).click();
  await card.locator(".option").first().click();
  await expect(card.getByTestId("command-state")).toContainText("queued for Mac");
  await expect(card.getByTestId("command-state")).toContainText("applied on Mac", { timeout: 10_000 });
});

test("review of a Mac run shows metadata only and queues the merge", async ({ page }) => {
  await page.goto(`${SERVER}#/network`);
  await page.getByRole("list", { name: "Review ready" }).getByRole("button", { name: /CSV export of open orders/ }).click();
  const panel = page.getByTestId("review-panel");
  await expect(panel.getByTestId("diff-on-mac")).toContainText("The diff is on Mac");
  await expect(panel.getByText("export/csv.go")).toBeVisible();
  await panel.getByRole("button", { name: "Merge" }).click();
  await expect(panel.getByTestId("review-queued")).toContainText("Queued for Mac");
});

test("spending limits: edit, validate, reset", async ({ page }) => {
  await page.goto("/?mock=1#/settings");
  const sec = page.getByTestId("spending");
  await expect(sec.getByTestId("spend-today")).toContainText("/ $50");
  await sec.getByTestId("spend-cap-s").fill("60");
  await expect(sec.getByTestId("spend-invalid")).toContainText("above the daily budget");
  await expect(sec.getByRole("button", { name: "Save limits" })).toBeDisabled();
  await sec.getByTestId("spend-cap-s").fill("2");
  await sec.getByTestId("spend-daily").fill("40");
  await sec.getByTestId("spend-monthly").fill("300");
  await sec.getByRole("button", { name: "Save limits" }).click();
  await expect(sec.getByTestId("spend-saved")).toBeVisible();
  await expect(sec.getByTestId("spend-today")).toContainText("/ $40");
  await expect(sec.getByTestId("spend-month")).toContainText("/ $300");
  await expect(sec).toContainText("set in the browser");
  await sec.getByRole("button", { name: "Reset to defaults" }).click();
  await expect(sec.getByTestId("spend-today")).toContainText("/ $50");
});

test("spending limits are read-only on the Mac", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/settings");
  const sec = page.getByTestId("spending");
  await expect(sec.getByTestId("spending-readonly")).toContainText("set on the server");
  await expect(sec.getByTestId("spend-daily")).toBeDisabled();
  await expect(sec.getByRole("button", { name: "Save limits" })).toHaveCount(0);
});

test("spending flags a Mac that sends no month spend", async ({ page }) => {
  await page.goto(`${SERVER}&oldmac=1#/settings`);
  const sec = page.getByTestId("spending");
  await expect(sec.getByTestId("spend-month-missing")).toContainText("Mac sends no month spend");
  await page.goto(`${SERVER}#/settings`);
  await expect(page.getByTestId("spending").getByTestId("spend-today")).toBeVisible();
  await expect(page.getByTestId("spend-month-missing")).toHaveCount(0);
});

test("plan limits panel and the dispatcher wait", async ({ page }) => {
  await page.goto(`${SERVER}#/costs`);
  const panel = page.getByTestId("plan-limits");
  const claudeMac = panel.locator('[data-testid="plan-reading"][data-tool="claude"][data-where="Mac"]');
  await expect(claudeMac).toContainText("5-hour");
  await expect(claudeMac).toContainText("84 %");
  await expect(claudeMac.getByTestId("plan-warn")).toBeVisible();
  await expect(panel.locator('[data-testid="plan-reading"][data-tool="codex"][data-where="VM"]')).toContainText("now reset");
  await expect(panel).toContainText("codex waits for the plan limit: weekly window at 93%");
  await expect(panel.getByTestId("plan-note")).toContainText("claude -p");

  await page.goto(`${SERVER}#/agents`);
  await expect(page.getByTestId("plan-waits")).toContainText("codex waits for the plan limit");
});

test("The owner clears a plan-limit reading and its wait goes away", async ({ page }) => {
  await page.goto(`${SERVER}#/costs`);
  const panel = page.getByTestId("plan-limits");
  const codexMac = panel.locator('[data-testid="plan-reading"][data-tool="codex"][data-where="Mac"]');
  await expect(panel).toContainText("codex waits for the plan limit");
  await codexMac.getByRole("button", { name: /Clear the ChatGPT \/ Codex reading from Mac/ }).click();
  await expect(codexMac).toHaveCount(0);
  await expect(panel).not.toContainText("codex waits for the plan limit");
});
