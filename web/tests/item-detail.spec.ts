import { expect, test } from "@playwright/test";

// T-17: a Board card opens an item-detail panel (drawer on desktop, full-screen sheet on a phone).
// Mock mode, see playwright.config.ts. `role=server` mimics the server role with a Mac's project.

test("a new quick-captured item opens, shows Ready with no notes, and closes with Esc", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const title = `Detail capture ${Date.now()}`;
  await page.getByTestId("new-task").click();
  const picker = page.getByTestId("capture").getByLabel("Project", { exact: true });
  await picker.selectOption("mobile-app");
  await page.getByPlaceholder("Describe a task, press Enter").fill(title);
  await page.getByPlaceholder("Describe a task, press Enter").press("Enter");
  await expect(page.getByRole("status").filter({ hasText: /Added T-\d+ to mobile-app/ })).toBeVisible();

  await page.getByTestId("capture").getByRole("button", { name: "Done" }).click();
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Tasks" }).click();
  const opener = page.getByRole("region", { name: "Ready" }).getByRole("button", { name: title });
  await opener.click();

  const detail = page.getByTestId("item-detail");
  await expect(detail).toBeVisible();
  await expect(detail).toContainText(title);
  await expect(detail.getByTestId("item-status")).toHaveText("Ready");
  await expect(detail.getByTestId("item-note")).toHaveCount(0);
  await expect(detail.getByText("No notes yet.")).toBeVisible();
  await expect(detail).toBeFocused();

  await page.keyboard.press("Escape");
  await expect(detail).toHaveCount(0);
  await expect(opener).toBeFocused();
});

test("an item with notes shows them, with Blocked and Evidence set apart; backdrop and close button close it", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  await page.getByRole("button", { name: "Rack label templates" }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail.getByTestId("item-status")).toHaveText("Blocked");
  const blocked = detail.getByTestId("item-note").filter({ hasText: /^Blocked/ });
  await expect(blocked).toContainText("I could not find where label sizes are configured");
  await expect(blocked).toHaveAttribute("data-kind", "blocked");
  await expect(detail.getByTestId("item-note").filter({ hasText: /^Branch/ })).toContainText("baton/T-14-rack-label-templates");
  // every action of the card stays available in the panel
  await expect(detail.getByRole("button", { name: "Retry T-14 with an agent" })).toBeVisible();
  await expect(detail.getByLabel("Move T-14")).toBeVisible();

  await detail.getByRole("button", { name: "Close item" }).click();
  await expect(detail).toHaveCount(0);

  await page.goto("/?mock=1#/board?project=baton");
  await page.getByRole("button", { name: "Usage ingest for Codex .jsonl.zst" }).click();
  const done = page.getByTestId("item-detail");
  await expect(done.getByTestId("item-note").filter({ hasText: /^Evidence/ })).toHaveAttribute("data-kind", "evidence");
  await page.mouse.click(10, 450);
  await expect(done).toHaveCount(0);
});

test("a Move from the panel keeps the panel open on the moved item", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  await page.getByRole("button", { name: "README with install and uninstall steps" }).click();
  const detail = page.getByTestId("item-detail");
  await detail.getByLabel("Move T-8").selectOption("blocked");
  await expect(detail.getByTestId("item-status")).toHaveText("Blocked");
});

test("a decision opens with its Options and Recommendation and no way to answer or move it", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  await page.getByRole("region", { name: "Needs decision" }).getByRole("button", { name: /Main-session default model/ }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail.getByTestId("item-status")).toHaveText("Needs decision");
  await expect(detail.getByTestId("item-note").filter({ hasText: /^Options/ })).toContainText("Keep Opus");
  await expect(detail.getByTestId("item-note").filter({ hasText: /^Recommendation/ })).toContainText("revisit");
  await expect(detail.getByTestId("item-note").filter({ hasText: /^Recommendation/ })).toHaveAttribute("data-kind", "decision");
  await expect(detail.getByRole("combobox")).toHaveCount(0);
  await expect(detail.getByRole("button", { name: /Run|Retry|Review/ })).toHaveCount(0);
});

test("a Mac-homed item on the server shows where it runs", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board?project=d-1.order-tracker");
  await page.getByRole("button", { name: "Parse DHL tracking webhook" }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail).toContainText("T-1");
  await expect(detail.getByTestId("where")).toHaveText(/Mac/);
  await expect(detail.getByTestId("item-status")).toHaveText("Ready");
});

test("an In review item keeps its Review button in the panel", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=acme-api");
  await page.getByRole("region", { name: "In review" }).getByRole("button", { name: "MDM wipe: two-step confirm for prod" }).click();
  const detail = page.getByTestId("item-detail");
  await detail.getByRole("button", { name: /Review/ }).click();
  await expect(page.getByTestId("item-detail")).toHaveCount(0);
  await expect(page.getByTestId("review-panel")).toBeVisible();
});

test("on a phone the panel is a full-screen sheet", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 });
  await page.goto("/?mock=1#/board?project=baton");
  // Keyboard, so the test does not depend on the page layout around the card at phone width.
  const opener = page.getByRole("region", { name: "Ready" }).getByRole("button", { name: "README with install and uninstall steps" });
  await opener.focus();
  await page.keyboard.press("Enter");
  const box = await page.getByTestId("item-detail").boundingBox();
  expect(box).not.toBeNull();
  expect(box?.width).toBeCloseTo(390, 0);
  expect(box?.height).toBeCloseTo(800, 0);
});

test("a closed panel does not pop back open when its item leaves the list and returns", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  await page.getByRole("region", { name: "Ready" }).getByRole("button", { name: "README with install and uninstall steps" }).click();
  await expect(page.getByTestId("item-detail")).toBeVisible();
  // another project: the open item is not in the list, so the panel goes away
  await page.evaluate(() => {
    window.location.hash = "#/board?project=billing-service";
  });
  await expect(page.getByTestId("item-detail")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Rack label templates" })).toBeVisible();
  await page.evaluate(() => {
    window.location.hash = "#/board?project=baton";
  });
  await expect(page.getByRole("button", { name: "README with install and uninstall steps" })).toBeVisible();
  await expect(page.getByTestId("item-detail")).toHaveCount(0);
});

test("Tab and Shift+Tab stay inside the panel", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  await page.getByRole("button", { name: "Rack label templates" }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail).toBeFocused();
  // Shift+Tab from the panel itself wraps to the last control, Tab from there to the first
  await page.keyboard.press("Shift+Tab");
  await expect(detail.getByLabel("Move T-14")).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(detail.getByRole("button", { name: "Close item" })).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(detail.getByLabel("Move T-14")).toBeFocused();
});

test("focus returns to the card title after Close and after a Move", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  const title = page.locator('[data-item-key="baton/T-8"]');
  await title.click();
  const detail = page.getByTestId("item-detail");
  await detail.getByRole("button", { name: "Close item" }).click();
  await expect(detail).toHaveCount(0);
  await expect(title).toBeFocused();

  // a Move re-creates the card in another column; Esc still lands on its title
  await title.click();
  await detail.getByLabel("Move T-8").selectOption("blocked");
  await expect(detail.getByTestId("item-status")).toHaveText("Blocked");
  await page.keyboard.press("Escape");
  await expect(detail).toHaveCount(0);
  await expect(page.locator('[data-item-key="baton/T-8"]')).toBeFocused();
});

test("after a merge the review panel hands focus to the moved card's title", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  const title = page.getByRole("region", { name: "In review" }).locator('[data-item-key="billing-service/T-9"]');
  await title.focus();
  await page.keyboard.press("Enter");
  await page.getByTestId("item-detail").getByRole("button", { name: /Review/ }).click();
  const panel = page.getByTestId("review-panel");
  await panel.getByRole("button", { name: /^Merge/ }).click();
  await expect(panel).toHaveCount(0);
  // the board refetches after the merge: the card is re-created in Done, and focus must end up on it
  const moved = page.getByRole("region", { name: "Done" }).locator('[data-item-key="billing-service/T-9"]');
  await expect(moved).toBeVisible();
  await expect(moved).toBeFocused();
});

// T-23: an item that names an unfinished task ("After T-7.") waits: the card and the panel say so and
// Run is off with the reason; once the dependency is Done the card is runnable again.
test("an item waiting for another task shows it and keeps Run off until that task is Done", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  const card = page.getByRole("article", { name: /T-9 Smoke test for the launchd install/ });
  await expect(card.getByTestId("card-waiting")).toHaveText("Waiting for T-7");
  const run = card.getByRole("button", { name: "Run T-9 now with an agent" });
  await expect(run).toBeDisabled();
  await expect(run).toHaveAttribute("title", /Waiting for T-7/);

  await card.getByRole("button", { name: "Smoke test for the launchd install" }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail.getByTestId("item-depends")).toContainText("T-7");
  await expect(detail.getByTestId("item-waiting")).toContainText("Waiting for T-7");
  await expect(detail.getByRole("button", { name: "Run T-9 now with an agent" })).toBeDisabled();
  await detail.getByRole("button", { name: "Close item" }).click();

  // T-7 is In progress; moving it to Done releases T-9
  await page.getByRole("article", { name: /T-7 Install launchd agent/ }).getByLabel("Move T-7").selectOption("done");
  await expect(card.getByTestId("card-waiting")).toHaveCount(0);
  await expect(card.getByRole("button", { name: "Run T-9 now with an agent" })).toBeEnabled();
});

test("two items waiting for each other are flagged as a possible cycle", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton");
  const card = page.getByRole("article", { name: /T-20 Chicken first/ });
  await expect(card.getByTestId("card-waiting")).toHaveText("Waiting for T-21 (possible cycle)");
  await expect(card.getByRole("button", { name: "Run T-20 now with an agent" })).toBeDisabled();
  await expect(page.getByRole("article", { name: /T-9 Smoke test/ }).getByTestId("card-waiting")).toHaveText("Waiting for T-7");
});
