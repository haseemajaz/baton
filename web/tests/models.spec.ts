import { expect, test } from "@playwright/test";

// Runs against the Vite dev server in mock mode (see playwright.config.ts).

const card = (page: import("@playwright/test").Page, id: string) =>
  page.locator(`[data-testid="engine-card"][data-engine="${id}"]`);

test("models view renders engines, profiles and the routing table", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  await expect(page.getByRole("heading", { name: "Models", level: 1 })).toBeVisible();
  await expect(page.getByTestId("engine-card")).toHaveCount(5);

  await expect(card(page, "claude").getByTestId("engine-ready")).toHaveText("Ready");
  await expect(card(page, "antigravity").getByTestId("engine-install")).toContainText("Not installed");
  await expect(card(page, "antigravity").getByText("Experimental", { exact: true })).toBeVisible();

  // gemini: key unset but google login ok, with a copyable set command
  const gem = card(page, "gemini");
  await expect(gem.getByTestId("engine-credential")).toHaveCount(2);
  await expect(gem.getByTestId("set-command")).toContainText("baton connector set gemini");
  await expect(gem.getByRole("button", { name: "Copy set command for gemini" })).toBeVisible();

  await expect(page.getByTestId("profile-card")).toHaveCount(2);
  await expect(page.getByTestId("profile-card").first()).toContainText("Runs through Claude Code");

  await expect(page.getByTestId("routing-source")).toContainText("defaults");
  await expect(page.getByTestId("route-size")).toHaveCount(3);
  await expect(page.getByLabel("s implementer model")).toHaveValue("claude-sonnet-5-5");
  await expect(page.getByLabel("l implementer model")).toHaveValue("claude-opus-5-5");
  await expect(page.getByText("Used by the dispatcher", { exact: true }).first()).toBeVisible();
  await expect(page.getByText("Not used by the dispatcher yet").first()).toBeVisible();
});

test("toggling an engine updates its state", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  const sw = page.getByRole("switch", { name: "Gemini CLI enabled" });
  await expect(sw).toHaveAttribute("aria-checked", "false");
  await sw.click();
  await expect(sw).toHaveAttribute("aria-checked", "true");
  await expect(card(page, "gemini")).toHaveAttribute("data-enabled", "true");

  // survives leaving and returning to the view (data is refetched)
  await page.goto("/?mock=1#/network");
  await page.goto("/?mock=1#/models");
  await expect(page.getByRole("switch", { name: "Gemini CLI enabled" })).toHaveAttribute("aria-checked", "true");
});

test("adding a fallback and saving persists", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  const save = page.getByTestId("routing-save");
  await expect(save).toBeDisabled();

  await page.getByRole("button", { name: "Add fallback for s implementer" }).click();
  await expect(page.getByTestId("route-fallback")).toHaveCount(1);
  await page.getByLabel("s implementer fallback 1 engine").selectOption("codex");
  await expect(page.getByLabel("s implementer fallback 1 model")).toHaveValue("gpt-5-codex");
  await expect(save).toBeEnabled();
  await save.click();
  await expect(page.getByTestId("routing-status")).toContainText("Saved");
  await expect(page.getByTestId("routing-source")).toContainText("your table");
  await expect(save).toBeDisabled();

  await page.goto("/?mock=1#/network");
  await page.goto("/?mock=1#/models");
  await expect(page.getByTestId("routing-source")).toContainText("your table");
  await expect(page.getByLabel("s implementer fallback 1 engine")).toHaveValue("codex");
  await expect(page.getByLabel("s implementer fallback 1 model")).toHaveValue("gpt-5-codex");
});

test("fallbacks can be reordered and removed, and the server error is shown inline", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  const add = page.getByRole("button", {
    name: "Add fallback for m implementer",
  });
  await add.click();
  await add.click();
  await page.getByLabel("m implementer fallback 1 engine").selectOption("codex");
  await page.getByLabel("m implementer fallback 2 engine").selectOption("gemini");
  await page.getByRole("button", { name: "Move m implementer fallback 2 up" }).click();
  await expect(page.getByLabel("m implementer fallback 1 engine")).toHaveValue("gemini");
  await expect(page.getByLabel("m implementer fallback 2 engine")).toHaveValue("codex");
  await page.getByRole("button", { name: "Remove m implementer fallback 1" }).click();
  await expect(page.getByLabel("m implementer fallback 1 engine")).toHaveValue("codex");

  // an empty model is refused by the server; the message appears inline
  await page.getByLabel("m implementer fallback 1 model").fill("");
  await page.getByTestId("routing-save").click();
  await expect(page.getByTestId("routing-error")).toContainText("model is required");
  await expect(page.getByTestId("routing-source")).toContainText("defaults");
});

test("Test shows a result", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  const c = card(page, "codex");
  await expect(c.getByTestId("engine-last-test")).toContainText("Not tested yet");
  // the label is up only while the test runs, so watch for it from before the click
  const button = c.getByRole("button", { name: "Test Codex" });
  await button.evaluate((el) => {
    const w = window as unknown as { labels: string[] };
    w.labels = [];
    new MutationObserver(() => w.labels.push(el.textContent ?? "")).observe(el, { childList: true, characterData: true, subtree: true });
  });
  await button.click();
  await expect(c.getByTestId("engine-test-result")).toContainText("Test passed");
  await expect(c.getByTestId("engine-last-test")).toContainText("passed");
  expect(await page.evaluate(() => (window as unknown as { labels: string[] }).labels.join("|"))).toContain("Testing");

  const a = card(page, "antigravity");
  await a.getByRole("button", { name: "Test Antigravity" }).click();
  await expect(a.getByTestId("engine-test-result")).toContainText("Test failed");
});

test("reset asks for confirmation before changing anything", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  // store a table first so a reset is observable
  await page.getByLabel("l implementer model").fill("claude-sonnet-5-5");
  await page.getByTestId("routing-save").click();
  await expect(page.getByTestId("routing-source")).toContainText("your table");

  await page.getByTestId("routing-reset").click();
  const confirm = page.getByTestId("routing-confirm");
  await expect(confirm).toBeVisible();
  await expect(page.getByTestId("routing-source")).toContainText("your table");

  await confirm.getByRole("button", { name: "Cancel" }).click();
  await expect(confirm).toHaveCount(0);
  await expect(page.getByLabel("l implementer model")).toHaveValue("claude-sonnet-5-5");

  await page.getByTestId("routing-reset").click();
  await page.getByTestId("routing-confirm").getByRole("button", { name: "Yes, reset" }).click();
  await expect(page.getByTestId("routing-source")).toContainText("defaults");
  await expect(page.getByLabel("l implementer model")).toHaveValue("claude-opus-5-5");
});

test("read-only role disables the controls and shows the reason", async ({ page }) => {
  await page.goto("/?mock=1&engines=readonly#/models");
  await expect(page.getByTestId("models-readonly")).toContainText("satellite");
  await expect(page.getByRole("switch", { name: "Codex enabled" })).toBeDisabled();
  await expect(page.getByLabel("s implementer model")).toBeDisabled();
  await expect(page.getByTestId("routing-reset")).toBeDisabled();
  await expect(page.getByTestId("routing-save")).toBeDisabled();
});

test("spend: Gemini needs a key limit recorded at the provider; a metered profile does not", async ({ page }) => {
  await page.goto("/?mock=1#/models");
  const gem = card(page, "gemini").getByTestId("engine-spend");
  await expect(gem).toHaveAttribute("data-spend-ok", "false");
  await expect(gem).toContainText("reports usage only when a run ends");
  await expect(card(page, "claude").getByTestId("engine-spend")).toContainText("bounded as before engines");
  await expect(card(page, "opencode").getByTestId("engine-spend")).toHaveAttribute("data-spend-ok", "true");
  await expect(page.getByTestId("profile-card").first().getByTestId("engine-spend-detail")).toContainText(
    "cost watchdog stops a run at its cap",
  );

  const field = gem.getByLabel("Key limit set at provider (USD)");
  await field.fill("25");
  await gem.getByRole("button", { name: "Save" }).click();
  await expect(gem).toHaveAttribute("data-spend-ok", "true");
  await expect(gem.getByTestId("engine-spend-detail")).toHaveText("Spend: key limit set at provider: $25");
  await gem.getByRole("button", { name: "Remove" }).click();
  await expect(gem).toHaveAttribute("data-spend-ok", "false");
  await expect(gem.getByLabel("Key limit set at provider (USD)")).toHaveValue("");
});

test("run cards name the engine and the provider profile", async ({ page }) => {
  await page.goto("/?mock=1#/agents");
  await expect(page.locator('[data-testid="dispatch-run"][data-run="r-0108"]')).toContainText("Claude via DeepSeek · deepseek-v4-pro");
  await expect(page.locator('[data-testid="dispatch-run"][data-run="r-0107"]')).toContainText("Claude · Sonnet 5.5");
});

test("models view renders when the server sends null lists (T-24)", async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.goto("/?mock=1&engines=nulls#/models");
  await expect(page.getByTestId("engine-card")).toHaveCount(5);
  await expect(card(page, "codex").getByTestId("engine-ready")).toBeVisible();
  await expect(card(page, "antigravity").getByTestId("engine-ready")).toBeVisible();
  await expect(page.getByTestId("profile-card")).toHaveCount(2);
  await expect(page.getByTestId("view-error")).toHaveCount(0);
  expect(errors).toEqual([]);
});

test("a view that fails to render shows its message and a Reload button", async ({ page }) => {
  await page.goto("/?mock=1&engines=malformed#/models");
  const err = page.getByTestId("view-error");
  await expect(err).toContainText("This view failed to load:");
  await expect(err.getByRole("button", { name: "Reload" })).toBeVisible();
  // the rest of the page is still there, and another view still works
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
  await page.getByRole("link", { name: /^Today/ }).click();
  await expect(page.getByTestId("view-error")).toHaveCount(0);
});
