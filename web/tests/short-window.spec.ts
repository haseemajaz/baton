import { expect, test } from "@playwright/test";

// T-92: the rail used to be taller than a laptop's browser window and pushed the bottom of every
// view off the screen: the chat box, the capture bar and the last rail entries.

const ASK = "/?mock=1&role=server&session=1#/ask";

for (const height of [900, 700, 560]) {
  test(`the shell fits a ${height} px window and every rail entry is reachable`, async ({ page }) => {
    await page.setViewportSize({ width: 1280, height });
    await page.goto("/?mock=1&role=server&session=1#/board");
    await expect(page.getByRole("region", { name: "Quick capture" })).toBeInViewport({ ratio: 1 });
    const main = await page.locator(".main").boundingBox();
    expect(main!.height).toBeLessThanOrEqual(height);
    const rail = page.getByRole("navigation", { name: "Sections" });
    await rail.getByRole("link", { name: "Setup" }).click();
    await expect(page).toHaveURL(/#\/setup/);
    await expect(rail.getByRole("link", { name: "Setup" })).toBeInViewport({ ratio: 1 });
  });

  test(`the message box stays on screen under a long conversation (${height} px)`, async ({ page }) => {
    await page.setViewportSize({ width: 1280, height });
    await page.goto(ASK);
    const input = page.getByTestId("ask-input");
    await expect(input).toBeInViewport({ ratio: 1 });
    // nothing else on this page looks like the message box
    await expect(page.getByRole("region", { name: "Quick capture" })).toHaveCount(0);
    for (let i = 1; i <= 3; i++) {
      await input.fill("baton: write the retry tests and document the retry");
      await input.press("Enter");
      await expect(page.getByTestId("ask-message")).toHaveCount(i * 2);
      await expect(input).toBeInViewport({ ratio: 1 });
      await expect(input).toBeFocused();
    }
    await expect(page.getByTestId("ask-message").last().getByTestId("ask-dismiss")).toBeInViewport();
  });
}

test("rail entries show their names, and Ask is in the top tabs on the server only", async ({ page }) => {
  await page.goto(ASK);
  const views = page.getByRole("navigation", { name: "Views" });
  await expect(views.getByRole("link", { name: "Ask" })).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("navigation", { name: "Sections" }).getByText("Autopilot")).toBeVisible();
  await page.goto("/?mock=1#/network");
  await expect(views.getByRole("link", { name: "Network" })).toBeVisible();
  await expect(views.getByRole("link", { name: "Ask" })).toHaveCount(0);
});

test("an answer that outlives the connection still arrives, without sending twice", async ({ page }) => {
  await page.goto(ASK);
  await page.getByTestId("ask-input").fill("!lost baton: add a retry \u{1F469}\u200D\u{1F4BB}"); // the server drops the joiner
  await page.getByTestId("ask-send").click();
  await expect(page.getByTestId("ask-thinking")).toBeVisible();
  await expect(page.getByTestId("ask-thinking")).toHaveCount(0, { timeout: 12_000 });
  await expect(page.getByTestId("ask-message")).toHaveCount(2);
  await expect(page.getByTestId("ask-error")).toHaveCount(0);
  await expect(page.getByTestId("ask-input")).toHaveValue("");
});

test("a message the server never got keeps its text and says why", async ({ page }) => {
  await page.goto(ASK);
  await page.getByTestId("ask-input").fill("!offline baton: add a retry");
  await page.getByTestId("ask-send").click();
  await expect(page.getByTestId("ask-error")).toBeVisible({ timeout: 12_000 });
  await expect(page.getByTestId("ask-input")).toHaveValue("!offline baton: add a retry");
});

test("the board search narrows the cards by title, id and project", async ({ page }) => {
  await page.goto("/?mock=1#/board");
  const cards = page.locator(".bcard");
  await expect(cards.first()).toBeVisible();
  const total = await cards.count();
  await page.getByTestId("board-search").fill("billing rack label");
  await expect(cards).toHaveCount(1);
  await expect(cards.first()).toContainText("Rack label templates");
  await page.getByTestId("board-search").fill("");
  await expect(cards).toHaveCount(total);
});
