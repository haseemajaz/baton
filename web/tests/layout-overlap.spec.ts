import { expect, test, type Locator } from "@playwright/test";

// Layout faults seen in the screenshots of 2026-12-22. Mock mode, see playwright.config.ts.

async function box(l: Locator) {
  const b = await l.boundingBox();
  if (!b) throw new Error("not visible");
  return b;
}

test("a run's engine label never covers its project name, and a long dispatcher state ends with an ellipsis", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/?mock=1#/agents");
  const rows = page.getByTestId("dispatch-run");
  await expect(rows.first()).toBeVisible();
  for (const row of await rows.all()) {
    const name = await box(row.locator(".runrow__title b"));
    const label = await box(row.locator(".runrow__head > .badge").first());
    const apart = name.x + name.width <= label.x || name.y + name.height <= label.y || label.y + label.height <= name.y;
    expect(apart, `${await row.innerText()}`).toBe(true);
    const own = await box(row);
    expect(label.x + label.width).toBeLessThanOrEqual(own.x + own.width);
  }
  const state = page.getByTestId("dispatch-state");
  expect(await state.evaluate((e) => [getComputedStyle(e).display, getComputedStyle(e).textOverflow])).toEqual(["block", "ellipsis"]);
});

test("the cards on Costs do not touch", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/?mock=1#/costs");
  const limits = await box(page.getByTestId("plan-limits"));
  const below = await box(page.locator("[data-testid=plan-limits] + .grid-2"));
  expect(below.y - (limits.y + limits.height)).toBeGreaterThanOrEqual(12);
});
