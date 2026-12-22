import { expect, test, type Page } from "@playwright/test";

// Compare with the configured width: a mobile browser widens the layout viewport to fit overflowing
// content, so window.innerWidth would follow the bug.
async function noHorizontalScroll(page: Page) {
  const scroll = await page.evaluate(() => document.scrollingElement?.scrollWidth ?? 0);
  expect(scroll, "page scrolls horizontally").toBeLessThanOrEqual(page.viewportSize()!.width);
}

// T-36 on a phone (390x844): the controls fold into a per-row menu, the checkbox and the bulk bar are touch-sized.

const SAT = "/?mock=1&sat=1#/projects";

test("the placement controls sit behind a per-row menu and the page does not scroll sideways", async ({ page }) => {
  await page.goto(SAT);
  const row = page.getByTestId("project-row").filter({ hasText: "mobile-app" });
  await expect(row.getByTestId("placement")).toContainText("only totals reach the server");
  const copy = row.getByRole("button", { name: "Copy details", exact: true });
  await expect(copy).toBeHidden();
  const menu = row.getByRole("button", { name: /Change…/ });
  await expect(menu).toHaveAttribute("aria-expanded", "false");
  await menu.tap();
  await expect(menu).toHaveAttribute("aria-expanded", "true");
  await expect(copy).toBeVisible();
  const box = (await copy.boundingBox())!;
  expect(box.height).toBeGreaterThanOrEqual(40);
  await expect(row.getByRole("tooltip")).toBeVisible(); // the reason a Work project has no move shows without hover
  await noHorizontalScroll(page);
});

test("select, then bulk-change from the sticky bar with full-width buttons", async ({ page }) => {
  await page.goto(SAT);
  const cb = page.getByRole("checkbox", { name: "Select mobile-app" });
  const cbBox = (await cb.boundingBox())!;
  expect(cbBox.width).toBeGreaterThanOrEqual(20);
  await cb.tap();
  await page.getByRole("checkbox", { name: "Select log-viewer" }).tap();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar).toBeInViewport();
  const btn = bar.getByRole("button", { name: "Copy details for 2 projects" });
  expect((await btn.boundingBox())!.height).toBeGreaterThanOrEqual(44);
  await btn.tap();
  const dlg = page.getByRole("dialog", { name: "Copy the details of 2 projects to the server?" });
  await expect(dlg.getByTestId("bulk-names").getByRole("listitem")).toHaveCount(2);
  await dlg.getByRole("button", { name: "Copy details" }).tap();
  await expect(page.getByTestId("bulk-results")).toContainText("2 of 2 done");
  await noHorizontalScroll(page);
});

test("a move preview opens under the row, full width", async ({ page }) => {
  await page.goto(SAT);
  const row = page.getByTestId("project-row").filter({ hasText: /^.*pipeline-bot/ });
  await row.getByRole("button", { name: /Change…/ }).tap();
  await row.getByRole("button", { name: "Move to the server…" }).tap();
  const preview = row.getByTestId("home-preview");
  await expect(preview).toContainText("Branches pushed: main");
  const pb = (await preview.boundingBox())!;
  const rb = (await row.boundingBox())!;
  expect(pb.width).toBeGreaterThan(rb.width * 0.8);
  await noHorizontalScroll(page);
});

test("server role on a phone: the reason a Work project has no move shows with nothing to fold", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/projects");
  const row = page.getByTestId("project-row").filter({ hasText: "mdm-mcp-server" });
  await expect(row.getByRole("button", { name: /Change…/ })).toHaveCount(0);
  await expect(row.getByRole("tooltip")).toBeVisible();
  await expect(row.getByRole("tooltip")).toContainText("Work projects never move to the server");
});
