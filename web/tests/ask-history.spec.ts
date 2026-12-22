import { expect, test } from "@playwright/test";

// T-87: past conversations, the model of one message and the typed commands. T-81: the installable app.

const ASK = "/?mock=1&role=server&session=1#/ask";

test("a past conversation is found by text and continued", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 760 });
  await page.goto(ASK);
  const input = page.getByTestId("ask-input");
  await input.fill("baton: retry the webhook");
  await input.press("Enter");
  await expect(page.getByTestId("ask-message")).toHaveCount(2);
  await page.getByRole("button", { name: "New conversation" }).click();
  await expect(page.getByTestId("ask-empty")).toBeVisible();
  await input.fill("baton: label printer");
  await input.press("Enter");
  await expect(page.getByTestId("ask-message")).toHaveCount(2);

  const send = (await page.getByTestId("ask-send").boundingBox())!;
  expect(send.x + send.width).toBeLessThanOrEqual(390);
  const model = (await page.getByTestId("ask-model").boundingBox())!;
  expect(model.x + model.width).toBeLessThanOrEqual(390);

  await page.getByTestId("ask-history").click();
  const list = page.getByTestId("ask-threads").getByRole("listitem");
  await expect(list).toHaveCount(2);
  await expect(list.first()).toContainText("current");
  await page.getByRole("searchbox", { name: "Search conversations" }).fill("WEBHOOK");
  await expect(list).toHaveCount(1);
  expect(await page.evaluate(() => document.scrollingElement!.scrollWidth)).toBeLessThanOrEqual(390);
  await list.first().getByRole("button").click();
  await expect(page.getByTestId("ask-message").first()).toContainText("retry the webhook");
  await expect(input).toBeVisible();
});

test("/new starts a conversation and /model picks the model", async ({ page }) => {
  await page.goto(ASK);
  const input = page.getByTestId("ask-input");
  await input.fill("baton: first");
  await input.press("Enter");
  await expect(page.getByTestId("ask-message")).toHaveCount(2);
  await input.fill("/new");
  await input.press("Enter");
  await expect(page.getByTestId("ask-empty")).toBeVisible();
  await expect(input).toHaveValue("");
  await input.fill("/model opus");
  await input.press("Enter");
  await expect(page.getByTestId("ask-model")).toHaveValue("opus");
  await input.fill("/model gpt hello");
  await input.press("Enter");
  await expect(page.getByTestId("ask-error")).toContainText("haiku, sonnet, opus");
  await expect(input).toHaveValue("/model gpt hello");
  await expect(page.getByTestId("ask-message")).toHaveCount(0);
});

test("the app can be installed: manifest and icons load", async ({ page, request }) => {
  await page.goto(ASK);
  const link = page.locator('link[rel="manifest"]');
  await expect(link).toHaveAttribute("crossorigin", "use-credentials");
  const m = (await (await request.get((await link.getAttribute("href"))!)).json()) as { display: string; icons: { src: string }[] };
  expect(m.display).toBe("standalone");
  for (const i of m.icons) {
    const res = await request.get(i.src);
    expect(res.headers()["content-type"]).toBe("image/png");
  }
});
