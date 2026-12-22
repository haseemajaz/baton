import { expect, test } from "@playwright/test";

// T-85: "How well agents do" in the Costs view, in mock mode.

const SERVER = "/?mock=1&role=server&session=1";

test("results per project and engine follow the 7/30/90 switch", async ({ page }) => {
  await page.goto("/?mock=1#/costs");
  const card = page.getByTestId("agent-metrics");
  await expect(card.getByRole("heading", { name: "How well agents do" })).toBeVisible();
  const range = card.getByRole("group", { name: "Range for agent results" });
  await expect(range.getByRole("button", { name: "30 days" })).toHaveAttribute("aria-pressed", "true");
  await expect(card.getByTestId("metrics-summary")).toContainText("43 task runs, 27 merged, success 69% (39 decided)");
  await expect(card.getByRole("region", { name: "Results by project" }).getByRole("row", { name: /website/ })).toContainText("78%");
  await expect(card.getByRole("region", { name: "Results by engine" }).getByRole("row", { name: /codex/ })).toBeVisible();
  await expect(card.getByRole("img", { name: "Task runs per week, last 30 days" })).toBeVisible();
  await expect(card.getByTestId("metrics-other")).toContainText("18 runs, $7.20");

  await expect(card.getByRole("region", { name: "Results by project" }).getByRole("columnheader", { name: "Stopped" })).toBeVisible();

  // Under five decided runs there is no percentage.
  await range.getByRole("button", { name: "7 days" }).click();
  await expect(card.getByRole("img", { name: "Task runs per week, last 7 days" })).toBeVisible();
  await expect(card.getByRole("region", { name: "Results by project" }).getByRole("row", { name: /order-tracker/ })).toContainText("too few");
  // A local Baton runs no network allowlist, so it says nothing about refused hosts.
  await expect(card.getByRole("heading", { name: "Connections the network proxy refused" })).toHaveCount(0);
});

test("the server lists the hosts agents were refused", async ({ page }) => {
  await page.goto(`${SERVER}#/costs`);
  const hosts = page.getByTestId("agent-metrics").getByRole("list", { name: "Refused hosts" });
  await expect(hosts.getByRole("listitem")).toHaveCount(2);
  await expect(hosts.getByRole("listitem").first()).toContainText("telemetry.example.com");
  await expect(hosts.getByRole("listitem").first()).toContainText("12×");
});

test("without runs it says so and points to the board", async ({ page }) => {
  await page.goto(`${SERVER}&norun=1#/costs`);
  const card = page.getByTestId("agent-metrics");
  await expect(card).toContainText("No task runs in the last 30 days.");
  await expect(card).toContainText("The proxy refused no connection in the last 30 days.");
  await expect(card.getByRole("table")).toHaveCount(0);
  await expect(card.getByRole("link", { name: "Open the board" })).toHaveAttribute("href", /board/);
});

test("it claims no more days of refused connections than are kept", async ({ page }) => {
  await page.goto(`${SERVER}&norun=1#/costs`);
  const card = page.getByTestId("agent-metrics");
  await card.getByRole("button", { name: "90 days" }).click();
  await expect(card).toContainText("The proxy refused no connection in the last 60 days.");
});

test("a window of a single week shows its cost as a number", async ({ page }) => {
  await page.goto("/?mock=1&oneweek=1#/costs");
  const card = page.getByTestId("agent-metrics");
  await expect(card.getByTestId("metrics-one-week")).toHaveText("$9.00");
  await expect(card).toContainText("Cost this week");
  await expect(card.getByRole("img", { name: /Weekly cost/ })).toHaveCount(0);
});

test("on a phone the tables scroll, not the page", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${SERVER}#/costs`);
  const card = page.getByTestId("agent-metrics");
  await expect(card.getByRole("region", { name: "Results by project" })).toBeVisible();
  await card.getByRole("button", { name: "90 days" }).click();
  await expect(card.getByRole("img", { name: "Task runs per week, last 90 days" })).toBeVisible();
  await page.waitForTimeout(300);
  expect(await page.evaluate(() => document.scrollingElement?.scrollWidth ?? 0)).toBeLessThanOrEqual(390);
  const box = await card.boundingBox();
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
});
