import { expect, test, type Page } from "@playwright/test";

// T-84: the log of a run and the searchable run history. Mock mode, see playwright.config.ts.

async function noHorizontalScroll(page: Page) {
  const width = page.viewportSize()!.width;
  expect(await page.evaluate(() => document.scrollingElement?.scrollWidth ?? 0)).toBeLessThanOrEqual(width);
}

test("the log of a running run opens from the dispatcher, follows new lines as text and returns focus", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  // The dispatcher's button: Run history has one with the same name, and either list may load first.
  const opener = page.locator(".runrow").getByRole("button", { name: "Log of the run T-7 in baton" });
  await opener.click();
  const log = page.getByTestId("run-log");
  await expect(log).toBeFocused();
  await expect(log.getByTestId("run-log-state")).toHaveText("Running");
  const lines = log.getByTestId("run-log-line");
  await expect(lines.nth(1)).toContainText("Read: internal/launchd/install.go");
  await expect(lines.nth(3)).toHaveAttribute("data-kind", "error");
  // markup in a log is text, never HTML
  await expect(lines.nth(4)).toContainText("<b>The second install</b>");
  await expect(log.locator("li b")).toHaveCount(0);
  await expect(lines.filter({ hasText: "file6.go" })).toHaveCount(1, { timeout: 8_000 });
  await expect(lines.filter({ hasText: "file7.go" })).toHaveCount(1, { timeout: 8_000 });
  await page.keyboard.press("Escape");
  await expect(log).toHaveCount(0);
  await expect(opener).toBeFocused();
});

test("a hidden page stops asking for the log", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  await page.getByRole("button", { name: "Log of the run T-7 in baton" }).first().click();
  const lines = page.getByTestId("run-log-line");
  await expect(lines).not.toHaveCount(0);
  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
  });
  await page.waitForTimeout(3_500); // a timer already set ends without a read
  const n = await lines.count();
  await page.waitForTimeout(3_500);
  await expect(lines).toHaveCount(n);
  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, get: () => false });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await expect(lines).toHaveCount(n + 1);
});

test("the item panel opens its run's log above itself; Escape closes only the log", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=baton&item=T-7");
  const detail = page.getByTestId("item-detail");
  await expect(detail).toBeVisible();
  const opener = detail.getByRole("button", { name: "Run log" });
  await opener.click();
  const log = page.getByTestId("run-log");
  await expect(log.getByTestId("run-log-line")).not.toHaveCount(0);
  await page.keyboard.press("Tab");
  await expect(log.getByRole("button", { name: "Close log" })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(log).toHaveCount(0);
  await expect(detail).toBeVisible();
  await expect(opener).toBeFocused();
});

test("run history finds a finished run, shows the end of its log and opens its item", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  const history = page.getByRole("region", { name: "Run history" });
  const rows = history.getByTestId("run-history-row");
  await expect(rows).toHaveCount(5);
  await history.getByTestId("run-search").fill("offline 100%");
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText("mobile-app");
  await rows.getByRole("button", { name: /^Log of the run/ }).click();
  const log = page.getByTestId("run-log");
  await expect(log.getByTestId("run-log-state")).toHaveText("Finished");
  await expect(log).toContainText("Earlier output is not shown.");
  // it opens at the end; scrolling up stops following
  await expect(log.getByTestId("run-log-line").last()).toBeInViewport();
  await log.getByRole("region", { name: "Log lines" }).evaluate((el) => el.scrollTo(0, 0));
  await log.getByRole("button", { name: "Go to the newest line" }).click();
  await expect(log.getByTestId("run-log-line").last()).toBeInViewport();
  await log.getByRole("button", { name: "Close log" }).click();

  await history.getByTestId("run-search").fill("nothing like this");
  await expect(history).toContainText("No run matches");
  await history.getByTestId("run-search").fill("label templates");
  await expect(rows).toHaveCount(1);
  await rows.getByRole("link").click();
  await expect(page.getByTestId("item-detail")).toContainText("Rack label templates");
});

test("a Mac's run says its log is on the Mac (server role)", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/agents");
  const row = page.getByTestId("run-history-row").filter({ hasText: "order-tracker" });
  await expect(row).toContainText("Log on Mac");
  await expect(row.getByRole("button")).toHaveCount(0);
});

test.describe("on a phone", () => {
  test.use({ viewport: { width: 390, height: 844 } });
  test("the history and the log do not scroll sideways", async ({ page }) => {
    await page.goto("/?mock=1#/agents");
    await expect(page.getByTestId("run-history-row")).toHaveCount(5);
    await noHorizontalScroll(page);
    await page.getByRole("button", { name: "Log of the run T-7 in baton" }).first().click();
    const log = page.getByTestId("run-log");
    await expect(log.getByTestId("run-log-line")).not.toHaveCount(0);
    await page.waitForTimeout(400);
    await noHorizontalScroll(page);
    const lines = log.getByRole("region", { name: "Log lines" });
    expect(await lines.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
    expect((await log.boundingBox())!.width).toBeLessThanOrEqual(390);
  });
});
