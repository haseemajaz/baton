import { expect, test, type Page } from "@playwright/test";

// T-79 in mock mode: a task's start time and one-off reminders.

const BOARD = "/?mock=1#/board?project=billing-service";

const open = async (page: Page, title: string) => {
  await page.getByRole("button", { name: title }).click();
  return page.getByTestId("item-detail");
};

test("a start time is set with Enter, shown on the card and removed", async ({ page }) => {
  await page.goto(BOARD);
  const detail = await open(page, "Export rack report as PDF");
  const when = detail.getByTestId("schedule-when");
  await when.fill("02:00");
  await when.press("Enter");
  await expect(detail.getByRole("status").filter({ hasText: "Start time set" })).toBeVisible();
  await expect(detail.getByTestId("item-start-at")).toHaveText("Starts 2026-12-25 02:00 at the earliest.");
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("card-start")).toHaveText("starts 2026-12-25 02:00");

  await open(page, "Export rack report as PDF");
  await detail.getByRole("button", { name: "Remove start time" }).click();
  await expect(detail.getByRole("status").filter({ hasText: "Start time removed" })).toBeVisible();
  await expect(detail.getByTestId("item-start-at")).toHaveCount(0);
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("card-start")).toHaveCount(0);
});

test("a refused time shows the reason and keeps what was typed", async ({ page }) => {
  await page.goto(BOARD);
  const detail = await open(page, "Export rack report as PDF");
  await detail.getByTestId("schedule-when").fill("whenever");
  await detail.getByRole("button", { name: "Start then" }).click();
  await expect(detail.getByRole("alert")).toContainText("is not a time I understand");
  await expect(detail.getByTestId("schedule-when")).toHaveValue("whenever");
});

test("an unreadable start time says the task is held", async ({ page }) => {
  await page.goto("/?mock=1&badstart=1#/board?project=billing-service");
  await expect(page.getByTestId("card-start")).toHaveText("start time unreadable: held");
  const detail = await open(page, "Export rack report as PDF");
  await expect(detail.getByTestId("item-start-at")).toContainText("held until it is fixed");
});

test("reminders: a double click adds one, it is cancelled, the sent ones are listed", async ({ page }) => {
  await page.goto("/?mock=1#/routines");
  const box = page.getByRole("region", { name: "Reminders" });
  await expect(box.getByRole("heading", { name: "Sent in the last week" })).toBeVisible();
  await expect(box).toContainText("Renew the wildcard certificate");
  await box.getByLabel("Remind me about").fill("Call Bob");
  await box.getByLabel("When").fill("tomorrow 14:00");
  await box.getByRole("button", { name: "Add reminder" }).dblclick();
  await expect(box.getByRole("status").filter({ hasText: "Reminder set for 2026-12-25 14:00" })).toBeVisible();
  await expect(box.getByRole("listitem").filter({ hasText: "Call Bob" })).toHaveCount(1);
  await box.getByRole("button", { name: "Cancel" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Cancel reminder" }).click();
  await expect(box.getByText("No reminders waiting.")).toBeVisible();
});

test("a reminder about an item is added from its panel", async ({ page }) => {
  await page.goto(BOARD);
  const detail = await open(page, "Export rack report as PDF");
  await detail.getByTestId("schedule-when").fill("friday");
  await detail.getByRole("button", { name: "Remind me" }).click();
  await expect(detail.getByRole("status").filter({ hasText: "Reminder set for" })).toBeVisible();
});

test("a satellite shows no start time or reminder controls", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/board?project=billing-service");
  const detail = await open(page, "Export rack report as PDF");
  await expect(detail.getByTestId("comment-input")).toBeVisible();
  await expect(detail.getByTestId("schedule-when")).toHaveCount(0);
});

test("the controls fit a phone", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(BOARD);
  const detail = await open(page, "Export rack report as PDF");
  await detail.getByTestId("schedule-when").fill("02:00");
  await detail.getByRole("button", { name: "Start then" }).click();
  await expect(detail.getByTestId("item-start-at")).toBeVisible();
  for (const name of ["Start then", "Remove start time", "Remind me"]) {
    const box = await detail.getByRole("button", { name }).boundingBox();
    expect(box!.x).toBeGreaterThanOrEqual(0);
    expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  }
  await page.goto("/?mock=1#/routines");
  await expect(page.getByRole("region", { name: "Reminders" })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});
