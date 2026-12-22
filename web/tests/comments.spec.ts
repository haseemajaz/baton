import { expect, test } from "@playwright/test";

// T-93: the owner's comments on a backlog item, written in the item panel.

test("a comment is added, shown and survives closing the panel", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  await page.getByRole("button", { name: "Rack label templates" }).click();
  const detail = page.getByTestId("item-detail");
  const input = detail.getByTestId("comment-input");
  await expect(detail.getByTestId("comment-send")).toBeDisabled();
  await input.fill("Use the small label.\nSecond line.");
  await input.press("ControlOrMeta+Enter");
  const c = detail.getByTestId("item-comment");
  await expect(c).toHaveCount(1);
  await expect(c).toContainText("Use the small label.\nSecond line.");
  await expect(input).toHaveValue("");
  await expect(detail.getByRole("status").filter({ hasText: "Comment added" })).toBeVisible();

  // an unsent draft is kept when the panel closes
  await input.fill("half a thou");
  await page.keyboard.press("Escape");
  await expect(detail).toHaveCount(0);
  await page.getByRole("button", { name: "Rack label templates" }).click();
  await expect(detail.getByTestId("item-comment")).toHaveCount(1);
  await expect(input).toHaveValue("half a thou");
});

test("a refused comment keeps its text and shows the reason", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  await page.getByRole("button", { name: "Rack label templates" }).click();
  await page.getByTestId("comment-input").fill("!fail");
  await page.getByTestId("comment-send").click();
  await expect(page.getByTestId("item-detail").getByRole("alert")).toContainText("try again");
  await expect(page.getByTestId("comment-input")).toHaveValue("!fail");
});

test("a comment on a Mac's item is queued for the Mac", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board?project=d-1.order-tracker");
  await page.getByRole("button", { name: "Parse DHL tracking webhook" }).click();
  const detail = page.getByTestId("item-detail");
  await expect(detail.getByText("its comments are not shown here")).toBeVisible();
  await detail.getByTestId("comment-input").fill("PPL first");
  await detail.getByTestId("comment-send").click();
  await expect(detail.getByRole("status").filter({ hasText: /queued for Mac/ }).first()).toBeVisible();
});
