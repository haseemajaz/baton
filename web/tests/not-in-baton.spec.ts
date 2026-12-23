import { expect, test } from "@playwright/test";

// T-38: discovered but untracked and ignored projects in the collapsed "Not in Baton" group, in mock mode.

const LOCAL = "/?mock=1#/projects";
const SERVER = "/?mock=1&role=server&session=1#/projects";

type Page = import("@playwright/test").Page;
const group = (page: Page) => page.getByTestId("not-in-baton");
const toggle = (page: Page) => group(page).getByRole("button", { name: /Not in Baton/ });
const row = (page: Page, name: string) => page.getByTestId("not-in-baton-row").filter({ hasText: name });

test("is collapsed, lists untracked and ignored projects, and Track moves one to the list", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  await expect(toggle(page)).toHaveAttribute("aria-expanded", "false");
  await expect(row(page, "internal-tools")).toBeHidden();
  await toggle(page).click();
  await expect(page.getByTestId("not-in-baton-row")).toHaveCount(3);
  await expect(row(page, "old-scripts")).toContainText("ignored");
  await expect(row(page, "old-scripts").getByRole("button", { name: /Ignore/ })).toHaveCount(0);
  await expect(page.getByTestId("not-in-baton-mac")).toHaveCount(0);
  await page.getByRole("button", { name: "Track old-scripts" }).click();
  await expect(row(page, "old-scripts")).toHaveCount(0);
  await expect(page.getByTestId("project-row")).toHaveCount(16);
});

test("Ignore asks first, then the project stays listed as ignored", async ({ page }) => {
  await page.goto(LOCAL);
  await toggle(page).click();
  await page.getByRole("button", { name: "Ignore internal-tools" }).click();
  await page.getByRole("button", { name: "Ignore project" }).click();
  await expect(row(page, "internal-tools")).toContainText("ignored");
  await expect(page.getByTestId("not-in-baton-row")).toHaveCount(3);
});

test("a search opens the group on a match", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByLabel("Search").fill("old-scr");
  await expect(row(page, "old-scripts")).toBeVisible();
  await expect(page.locator("p.empty")).toHaveCount(0);
});

test("the server says the Macs' untracked projects are not known and names no work project", async ({ page }) => {
  await page.goto(SERVER);
  await toggle(page).click();
  await expect(page.getByTestId("not-in-baton-mac")).toContainText("Macs");
  await expect(row(page, "internal-tools")).toBeVisible();
  await expect(row(page, "chat-bot")).toHaveCount(0);
});

test("fits a 390 px wide screen", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(LOCAL);
  await toggle(page).click();
  const track = row(page, "internal-tools").getByRole("button", { name: "Track internal-tools" });
  await track.scrollIntoViewIfNeeded();
  await expect(track).toBeInViewport({ ratio: 1 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBeLessThanOrEqual(0);
});
