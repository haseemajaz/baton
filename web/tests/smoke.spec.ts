import { expect, test } from "@playwright/test";

// Runs against the Vite dev server in mock mode (see playwright.config.ts).

test("network shows the centre card and project cards", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const centre = page.getByTestId("center-card");
  await expect(centre).toBeVisible();
  await expect(centre.getByRole("heading", { name: /Baton/ })).toBeVisible();
  await expect(page.getByTestId("project-card").first()).toBeVisible();
  expect(await page.getByTestId("project-card").count()).toBeGreaterThanOrEqual(5);
});

test("answering a decision removes it from Needs you", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const needs = page.getByRole("complementary").getByRole("list", { name: "Open decisions" });
  const card = needs.getByRole("article", { name: /Shrink ~\/code\/work\/AGENTS\.md to core \+ skills/ });
  await expect(card).toBeVisible();

  await card.getByRole("button", { name: /Shrink ~\/code\/work\/AGENTS\.md/ }).click();
  await expect(card.getByText("Change", { exact: true })).toBeVisible();
  await card.locator(".option").first().click();

  await expect(card).toHaveCount(0);
  await expect(needs.getByRole("article", { name: /Add ~\/code\/private\/AGENTS\.md/ })).toBeVisible();
});

test("a failed apply keeps the decision open with the error", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const needs = page.getByRole("complementary").getByRole("list", { name: "Open decisions" });
  const card = needs.getByRole("article", { name: /Shrink ~\/code\/work\/AGENTS\.md to core \+ skills/ });
  await card.getByRole("button", { name: /Shrink ~\/code\/work\/AGENTS\.md/ }).click();
  await card.getByPlaceholder("Or write your answer").fill("!fail");
  await card.getByRole("button", { name: "Answer" }).click();

  await expect(card.getByRole("alert")).toContainText("does not apply");
  await expect(card).toBeVisible();
  await expect(card.locator(".option").first()).toBeEnabled();
});

test("a saved answer with a warning stays until closed", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const needs = page.getByRole("complementary").getByRole("list", { name: "Open decisions" });
  const card = needs.getByRole("article", { name: /Shrink ~\/code\/work\/AGENTS\.md to core \+ skills/ });
  await card.getByRole("button", { name: /Shrink ~\/code\/work\/AGENTS\.md/ }).click();
  await card.getByPlaceholder("Or write your answer").fill("!warn");
  await card.getByRole("button", { name: "Answer" }).click();

  await expect(card.getByRole("alert")).toContainText("brain note locked");
  await expect(card.locator(".option").first()).toBeDisabled();
  await card.getByRole("button", { name: "Close" }).click();
  await expect(card).toHaveCount(0);
});

test("quick capture adds an item that shows on Board", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const title = `Smoke capture ${Date.now()}`;
  const picker = page.getByRole("region", { name: "Quick capture" }).getByLabel("Project", { exact: true });
  await expect(picker.locator('option[value="mobile-app"]')).toHaveCount(1);
  await picker.selectOption("mobile-app");
  await page.getByPlaceholder("Describe a task, press Enter").fill(title);
  await page.getByPlaceholder("Describe a task, press Enter").press("Enter");
  await expect(page.getByRole("status").filter({ hasText: /Added T-\d+ to mobile-app/ })).toBeVisible();

  await page.getByRole("navigation", { name: "Views" }).getByRole("link", { name: "Board" }).click();
  const ready = page.getByRole("region", { name: "Ready" });
  await expect(ready.getByText(title)).toBeVisible();
});

/* ---------- stage 2 ---------- */

test("agents view lists approval first", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  const cards = page.getByTestId("agent-card");
  await expect(cards.first()).toBeVisible();
  expect(await cards.count()).toBeGreaterThanOrEqual(5);
  await expect(cards.first()).toHaveAttribute("data-state", "approval");
  const states = await cards.evaluateAll((els) => els.map((e) => e.getAttribute("data-state")));
  const order = ["approval", "waiting", "working", "idle", "ended"];
  const ranks = states.map((s) => order.indexOf(s ?? ""));
  expect(ranks).toEqual([...ranks].sort((a, b) => a - b));
  await expect(page.getByRole("list", { name: "System health" }).getByText("Hooks")).toBeVisible();
});

test("dispatch pause toggles", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  const panel = page.getByRole("region", { name: "Dispatcher" });
  await expect(panel.getByText(/\$\d+\.\d{2}/).first()).toBeVisible();
  await expect(panel.getByText("/ $50 today")).toBeVisible();
  await panel.getByRole("button", { name: "Pause" }).click();
  await expect(panel.getByTestId("dispatch-state")).toHaveText("Paused");
  await expect(panel.getByRole("button", { name: "Resume" })).toBeVisible();
  await panel.getByRole("button", { name: "Resume" }).click();
  await expect(panel.getByRole("button", { name: "Pause" })).toBeVisible();
  await expect(panel.getByTestId("dispatch-state")).not.toHaveText("Paused");
});

test("review panel merge shows conflict error and stays open", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const reviews = page.getByRole("complementary").getByRole("list", { name: "Review ready" });
  await reviews.getByRole("button", { name: /Search by device and user/ }).click();
  const panel = page.getByRole("dialog", { name: /Search by device and user/ });
  await expect(panel).toBeVisible();
  await expect(panel.getByText("app/search.py").first()).toBeVisible();
  await panel.getByRole("button", { name: "Merge" }).click();
  await expect(panel.getByRole("alert")).toContainText("merge conflict");
  await expect(panel).toBeVisible();
  await expect(panel.getByRole("button", { name: "Merge" })).toBeEnabled();
  await page.keyboard.press("Escape");
  await expect(panel).toHaveCount(0);
});

test("brain view shows feed and conflict warning", async ({ page }) => {
  await page.goto("/?mock=1#/brain");
  await expect(page.getByRole("heading", { name: "Brain", level: 1 })).toBeVisible();
  const feed = page.getByRole("list", { name: "Brain activity" });
  await expect(feed.getByTestId("brain-feed-item").first()).toBeVisible();
  expect(await feed.getByTestId("brain-feed-item").count()).toBeGreaterThanOrEqual(5);
  const link = feed.locator('a[href^="obsidian://open?vault=Brain&file="]').first();
  await expect(link).toBeVisible();
  await expect(page.getByTestId("conflict-warning")).toContainText("conflict");
  await expect(page.getByTestId("conflict-warning")).toContainText("Baton 2.md");
  await expect(page.getByRole("heading", { name: "Needs a note" })).toBeVisible();
});

test("network shows brain node and agent rings", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  await expect(page.getByTestId("brain-node")).toBeVisible();
  const cards = page.getByTestId("project-card");
  await expect(cards.first()).toBeVisible();
  await expect(cards.locator('[data-testid="agent-avatar"][data-state="working"]').first()).toBeVisible();
  await expect(cards.locator('[data-testid="agent-avatar"][data-state="approval"]').first()).toBeVisible();
  await expect(page.getByTestId("center-counts")).toContainText("waiting for you");
  await expect(page.getByTestId("center-counts")).toContainText("need approval");
});
