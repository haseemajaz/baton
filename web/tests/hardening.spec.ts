import { expect, test } from "@playwright/test";

// T-56 in mock mode: the failure circuit breaker and the drain in the dispatcher panel, the project
// skip reason, the monthly and per-project caps in Settings, and the web-tools opt-in.

const SERVER = "/?mock=1&role=server&session=1";

test("a tripped breaker is shown and the owner resets it", async ({ page }) => {
  await page.goto(`${SERVER}&breaker=1#/agents`);
  const panel = page.getByRole("region", { name: "Dispatcher" });
  await expect(panel.getByTestId("dispatch-state")).toContainText("Circuit breaker tripped");
  const tripped = panel.getByTestId("breaker-tripped");
  await expect(tripped).toContainText("3 infrastructure failures");
  await expect(tripped).toContainText("anthropic 529");
  await expect(panel.getByTestId("breaker-skipped")).toContainText("is skipped: circuit breaker: 3 failures in a row");
  await expect(panel.getByTestId("breaker-waiting")).toContainText("2 items back in Ready");
  await tripped.getByTestId("breaker-reset").click();
  await expect(panel.getByTestId("breaker-tripped")).toHaveCount(0);
  await expect(panel.getByTestId("breaker-skipped")).toHaveCount(0);
  await expect(panel.getByTestId("dispatch-state")).not.toContainText("Circuit breaker");
});

test("a project skipped after three failures says why, in the panel and in Projects", async ({ page }) => {
  await page.goto(`${SERVER}&skipped=1#/agents`);
  const panel = page.getByRole("region", { name: "Dispatcher" });
  await expect(panel.getByTestId("breaker-tripped")).toHaveCount(0);
  await expect(panel.getByTestId("breaker-skipped")).toContainText("skipped until");
  await page.goto(`${SERVER}&skipped=1#/projects`);
  const row = page.getByTestId("project-row").filter({ hasText: "knowledge-base" }).first();
  await expect(row.getByTestId("breaker-skip")).toContainText("3 failures in a row");
  await page.goto(`${SERVER}#/projects`);
  await expect(page.getByTestId("breaker-skip")).toHaveCount(0);
});

test("a deploy drain is shown", async ({ page }) => {
  await page.goto(`${SERVER}&drain=1#/agents`);
  const panel = page.getByRole("region", { name: "Dispatcher" });
  await expect(panel.getByTestId("dispatch-state")).toContainText("Draining for a deploy");
  await expect(panel.getByTestId("dispatch-draining")).toContainText("nothing new starts");
});

test("the agent network line shows refused hosts", async ({ page }) => {
  await page.goto(`${SERVER}#/agents`);
  await expect(page.getByTestId("egress-denied")).toContainText("3 requests to hosts off the allowlist refused");
  await expect(page.getByTestId("egress-denied")).toContainText("telemetry.example.net x2");
});

test("spending: the monthly default and per-project budgets", async ({ page }) => {
  await page.goto("/?mock=1#/settings");
  const sec = page.getByTestId("spending");
  await expect(sec.getByTestId("spend-monthly")).toHaveValue("300");
  await expect(sec.getByTestId("spend-project-daily")).toHaveValue("20");
  await expect(sec.getByTestId("spend-month")).toContainText("/ $300");
  await sec.getByTestId("spend-project-daily").fill("15");
  await sec.getByTestId("spend-projects").locator("summary").click();
  const first = sec.getByTestId("spend-projects").locator("input").first();
  await first.fill("35");
  await sec.getByRole("button", { name: "Save limits" }).click();
  await expect(sec.getByTestId("spend-saved")).toBeVisible();
  await expect(sec.getByTestId("spend-project-daily")).toHaveValue("15");
  await expect(sec.getByTestId("spend-projects").locator("input").first()).toHaveValue("35");
  await sec.getByTestId("spend-project-daily").fill("-1");
  await expect(sec.getByTestId("spend-invalid")).toContainText("A project's daily budget");
  await sec.getByRole("button", { name: "Reset to defaults" }).click();
  await expect(sec.getByTestId("spend-project-daily")).toHaveValue("20");
});

test("web tools for a project's unattended runs: off by default, allowing needs a passkey", async ({ page }) => {
  await page.goto(`${SERVER}&nopasskey=1#/projects`);
  const row = page.locator('[data-testid="project-row"]:has([data-testid="agent-web"])').first();
  const btn = row.getByTestId("agent-web");
  await expect(btn).toHaveText("Web tools off");
  await btn.click();
  await expect(row.getByTestId("agent-web-error")).toContainText("passkey");
  await expect(btn).toHaveText("Web tools off");

  await page.goto(`${SERVER}#/projects`);
  const row2 = page.locator('[data-testid="project-row"]:has([data-testid="agent-web"])').first();
  await row2.getByTestId("agent-web").click();
  await expect(row2.getByTestId("agent-web")).toHaveText("Web tools on");
  await row2.getByTestId("agent-web").click();
  await expect(row2.getByTestId("agent-web")).toHaveText("Web tools off");
});

test("local role shows none of the server-only controls", async ({ page }) => {
  await page.goto("/?mock=1#/projects");
  await expect(page.getByTestId("project-row").first()).toBeVisible();
  await expect(page.getByTestId("agent-web")).toHaveCount(0);
  await expect(page.getByTestId("egress-denied")).toHaveCount(0);
});
