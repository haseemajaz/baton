import { expect, test } from "@playwright/test";

test("slash opens New task, Esc closes it and focus returns", async ({ page }) => {
  await page.goto("/?mock=1#/costs");
  await page.getByTestId("new-task").focus();
  await page.keyboard.press("/");
  const dlg = page.getByTestId("capture");
  await expect(dlg).toBeVisible();
  await expect(dlg.getByLabel("What should be done?")).toBeFocused();
  await expect(dlg.getByLabel("What should be done?")).toHaveValue("");
  await page.keyboard.press("Escape");
  await expect(dlg).toBeHidden();
  await expect(page.getByTestId("new-task")).toBeFocused();
});

test("the Today badge follows the open count on every page", async ({ page }) => {
  await page.goto("/?mock=1#/costs");
  const badge = page.getByTestId("nav-waiting");
  await expect(badge).toBeVisible();
  const n = Number(await badge.innerText());
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: /^Today/ }).click();
  const card = page.getByRole("list", { name: "Open decisions" }).getByRole("article", { name: /Shrink ~\/code\/work\/AGENTS\.md/ });
  await card.getByRole("button", { name: /Shrink/ }).click();
  await card.locator(".option").first().click();
  await expect(badge).toHaveText(String(n - 1));
});
