import { expect, test } from "@playwright/test";

// Collapsible aside (T-35): runs in the "chromium" project (1440x900). Mock mode like the rest.

const KEY = "baton.aside.collapsed";

async function mainWidth(page: import("@playwright/test").Page) {
  return (await page.locator(".main").boundingBox())!.width;
}

test("the aside collapses and expands, and the main area follows", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  const hide = aside.getByRole("button", { name: "Hide panel" });
  await expect(hide).toHaveAttribute("aria-expanded", "true");
  await expect(hide).toHaveAttribute("aria-controls", "aside-body");
  await expect(page.getByRole("heading", { name: "Needs you" })).toBeVisible();
  const open = await mainWidth(page);

  await hide.click();
  const show = aside.getByRole("button", { name: /Show side panel/ });
  await expect(show).toBeVisible();
  await expect(show).toHaveAttribute("aria-expanded", "false");
  await expect(page.getByRole("heading", { name: "Needs you" })).toBeHidden();
  await expect(hide).toBeHidden();
  // focus moves to the control that replaced the pressed one
  await expect(show).toBeFocused();
  await expect.poll(() => mainWidth(page)).toBeGreaterThan(open + 250);
  await expect.poll(async () => (await aside.boundingBox())!.width).toBeLessThan(80);

  await show.click();
  await expect(page.getByRole("heading", { name: "Needs you" })).toBeVisible();
  await expect(hide).toBeFocused();
  await expect.poll(() => mainWidth(page)).toBeLessThanOrEqual(open + 1);
});

test("the choice survives a reload", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  // default is expanded
  await expect(aside.getByRole("button", { name: "Hide panel" })).toBeVisible();
  await aside.getByRole("button", { name: "Hide panel" }).click();
  expect(await page.evaluate((k) => localStorage.getItem(k), KEY)).toBe("1");

  await page.reload();
  await expect(aside.getByRole("button", { name: /Show side panel/ })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Needs you" })).toBeHidden();

  await aside.getByRole("button", { name: /Show side panel/ }).click();
  expect(await page.evaluate((k) => localStorage.getItem(k), KEY)).toBe("0");
  await page.reload();
  await expect(aside.getByRole("button", { name: "Hide panel" })).toBeVisible();
});

test("the collapsed strip shows the Needs you count", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  const count = aside.locator("section[aria-labelledby='needs-h'] .count");
  await expect(count).toBeVisible();
  const n = Number(await count.innerText());
  expect(n).toBeGreaterThan(0);

  await aside.getByRole("button", { name: "Hide panel" }).click();
  await expect(page.getByTestId("aside-badge")).toHaveText(String(n));
  await expect(aside.getByRole("button", { name: `Show side panel, ${n} need you` })).toBeVisible();
});

test("the toggle works from the keyboard", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  await aside.getByRole("button", { name: "Hide panel" }).focus();
  await page.keyboard.press("Enter");
  const show = aside.getByRole("button", { name: /Show side panel/ });
  await expect(show).toBeFocused();
  await page.keyboard.press("Space");
  await expect(aside.getByRole("button", { name: "Hide panel" })).toBeFocused();
});

test("the open aside keeps its full height budget at 1280x720", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  const pulse = aside.locator("section[aria-labelledby='pulse-h']");
  const activity = aside.locator("section.panel--activity");
  await expect(activity).toBeVisible();
  // the toggle lives in the Pulse header, so nothing sits above the first panel
  await expect(pulse.getByRole("button", { name: "Hide panel" })).toBeVisible();
  await expect.poll(async () => (await pulse.boundingBox())!.y).toBeLessThanOrEqual(17);
  const box = (await activity.boundingBox())!;
  expect(box.height).toBeGreaterThanOrEqual(160);
  expect(box.y + box.height).toBeLessThanOrEqual(720 - 16);
  const fits = await aside.locator(".aside__body").evaluate((el) => el.scrollHeight <= el.clientHeight + 1);
  expect(fits, "aside content is clipped").toBe(true);
});

test("collapse and expand at the 328px tier (1100px wide)", async ({ page }) => {
  await page.setViewportSize({ width: 1100, height: 800 });
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  await expect.poll(async () => (await aside.boundingBox())!.width).toBeGreaterThan(320);
  expect((await aside.boundingBox())!.width).toBeLessThanOrEqual(330);
  const open = await mainWidth(page);
  await aside.getByRole("button", { name: "Hide panel" }).click();
  await expect.poll(async () => (await aside.boundingBox())!.width).toBeLessThan(80);
  await expect.poll(() => mainWidth(page)).toBeGreaterThan(open + 250);
  await aside.getByRole("button", { name: /Show side panel/ }).click();
  await expect.poll(async () => (await aside.boundingBox())!.width).toBeGreaterThan(320);
  await expect.poll(() => mainWidth(page)).toBeLessThanOrEqual(open + 1);
});

test("an open decision still folds the activity panel to its header", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  const activity = aside.locator("section.panel--activity");
  await expect(activity).toBeVisible();
  const before = (await activity.boundingBox())!.height;
  const card = aside.getByRole("list", { name: "Open decisions" }).getByRole("article").first();
  await card.getByRole("button").first().click();
  await expect(aside.locator(".dcard[data-open='true']")).toHaveCount(1);
  await expect.poll(async () => (await activity.boundingBox())!.height).toBeLessThan(80);
  expect(before).toBeGreaterThan(150);
  await expect(activity.locator(".panel__head")).toBeVisible();
});

test("the badge drops a decision as soon as it is answered", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const aside = page.getByRole("complementary");
  const count = aside.locator("section[aria-labelledby='needs-h'] .count");
  const n = Number(await count.innerText());
  const card = aside.getByRole("list", { name: "Open decisions" }).getByRole("article", { name: /Shrink ~\/code\/work\/AGENTS\.md to core \+ skills/ });
  await card.getByRole("button", { name: /Shrink ~\/code\/work\/AGENTS\.md/ }).click();
  await card.locator(".option").first().click();
  await expect(card).toHaveCount(0);
  await aside.getByRole("button", { name: "Hide panel" }).click();
  await expect(page.getByTestId("aside-badge")).toHaveText(String(n - 1));
});
