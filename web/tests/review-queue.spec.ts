import { expect, test, type Page } from "@playwright/test";

// Review queue (T-73) in mock mode: the AI review's verdicts on the Board, Merge and Merge all
// approved at the approved commit, and the stale branch's Rebase via agent and Discard.

const BOARD = "/?mock=1#/board";
const openQueue = async (page: Page) => {
  await page.goto(BOARD);
  await page.getByTestId("review-queue").getByRole("button", { name: "Show" }).click();
};
const row = (page: Page, item: string) => page.getByTestId("review-queue-item").filter({ hasText: item });

test("Review queue: verdicts, stale branch and Merge all approved", async ({ page }) => {
  await openQueue(page);
  const queue = page.getByTestId("review-queue");
  await expect(queue).toContainText("3 in review · 2 reviewed OK · 1 stale");
  await expect(queue.getByRole("list", { name: "Reviewed OK" })).toContainText("Patch panel CSV import");
  await expect(row(page, "Patch panel CSV import")).toContainText("AI: approved");
  await expect(row(page, "Patch panel CSV import")).toContainText("→ main");
  await expect(row(page, "MDM wipe: two-step confirm for prod").getByTestId("review-queue-look")).toBeVisible();
  await expect(row(page, "Search by device and user")).toContainText("AI: changes asked");
  await expect(row(page, "Search by device and user")).toContainText("The search ignores the user filter.");
  await expect(row(page, "Search by device and user").getByTestId("review-queue-stale")).toHaveText("stale: conflicts with main");
  // no Merge where the AI did not approve
  await expect(row(page, "Search by device and user").getByRole("button", { name: /^Merge/ })).toHaveCount(0);

  // Merge all approved leaves the run that needs a look out
  await page.getByRole("button", { name: "Merge all approved" }).click();
  const dlg = page.getByRole("dialog", { name: "Merge every approved run?" });
  await expect(dlg).toContainText("exactly the commit the AI review approved");
  await expect(dlg).toContainText("1 approved run(s) that need your look are left out");
  await expect(dlg.locator("li")).toHaveCount(1);
  await expect(dlg).toContainText("billing-service T-9 → main: Patch panel CSV import");
  await dlg.getByRole("button", { name: "Merge 1" }).click();
  await expect(queue.getByRole("status")).toHaveText("Merged 1 of 1.");
  await expect(row(page, "Patch panel CSV import")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Merge all approved" })).toHaveCount(0);
});

test("Review queue: a run that needs a look merges alone after naming its branch", async ({ page }) => {
  await openQueue(page);
  await page.getByRole("button", { name: "Merge acme-api T-13" }).click();
  const dlg = page.getByRole("dialog", { name: "Merge T-13 into main?" });
  await expect(dlg).toContainText("It needs your look: production line main; tagged #prod.");
  await dlg.getByRole("button", { name: "Merge into main" }).click();
  // the mock's dirty main tree refuses the merge itself: the refusal is shown, not a bulk skip
  await expect(page.getByTestId("review-queue").getByRole("alert")).toContainText("main working tree is not clean");
});

test("Review queue: per-item Merge", async ({ page }) => {
  await openQueue(page);
  await page.getByRole("button", { name: "Merge billing-service T-9" }).click();
  await expect(row(page, "Patch panel CSV import")).toHaveCount(0);
});

test("Review queue: Rebase via agent sends the stale run back", async ({ page }) => {
  await openQueue(page);
  await page.getByRole("button", { name: "Rebase log-viewer T-6 via agent" }).click();
  const dlg = page.getByRole("dialog", { name: "Send T-6 back to its agent?" });
  await expect(dlg).toContainText("paid from the budget");
  await dlg.getByRole("button", { name: "Send back" }).click();
  await expect(row(page, "Search by device and user")).toHaveCount(0);
  await expect(page.getByTestId("review-queue")).toContainText("0 stale");
});

test("Review queue: Discard a stale run after one plain sentence", async ({ page }) => {
  await openQueue(page);
  await page.getByRole("button", { name: "Discard log-viewer T-6" }).click();
  const dlg = page.getByRole("dialog", { name: "Discard T-6?" });
  await expect(dlg).toContainText("The branch and worktree of T-6 in log-viewer are deleted and the item moves to Blocked.");
  await dlg.getByRole("button", { name: "Discard" }).click();
  await expect(row(page, "Search by device and user")).toHaveCount(0);
});

test("Review queue: folded by default, the Board keeps its columns", async ({ page }) => {
  await page.goto(BOARD);
  await expect(page.getByTestId("review-queue")).toContainText("2 reviewed OK");
  await expect(page.getByTestId("review-queue-item")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Merge all approved" })).toBeVisible();
});

test("Autopilot: the AI review for every project switch", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/autopilot");
  const card = page.getByTestId("autopilot-review-all");
  await expect(page.getByTestId("autopilot-review-all-state")).toHaveText("On");
  await card.getByRole("button", { name: "Turn off" }).click();
  await expect(page.getByTestId("autopilot-review-all-state")).toHaveText("Off");
  await card.getByRole("button", { name: "Turn on" }).click();
  const dlg = page.getByRole("dialog", { name: "Review every project's runs?" });
  await dlg.getByRole("button", { name: "Turn on" }).click();
  await expect(page.getByTestId("autopilot-review-all-state")).toHaveText("On");
});
