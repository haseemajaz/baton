import { expect, test, type Page } from "@playwright/test";

// T-37: from the server UI the placement controls of Mac projects work through satellite commands
// (the Mac runs headless). The mock plays the Mac: it answers a queued command after `macdelay` ms.

const SERVER = "/?mock=1&role=server&session=1#/projects";
const OFFLINE = "/?mock=1&role=server&session=1&macoffline=1#/projects";
const SLOW = "/?mock=1&role=server&session=1&macdelay=4000#/projects";

const row = (page: Page, name: string) =>
  page.getByTestId("project-row").filter({ has: page.getByTestId("project-row-name").filter({ hasText: new RegExp(`^${name}(, open on the Board)?$`) }) });
const where = (page: Page, name: string) => row(page, name).getByTestId("placement");

test("a private Mac project moves from the server: preview from the Mac, then one confirmation", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "pipeline-bot");
  await expect(where(page, "pipeline-bot")).toContainText("On the Mac only");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  const panel = r.getByTestId("placement-panel");
  // the Mac's preview looks exactly like the local one
  await expect(panel.getByTestId("home-preview")).toContainText("Branches pushed: main");
  await expect(panel.getByTestId("home-preview")).toContainText("Left on the Mac: baton/T-1");
  await panel.getByRole("button", { name: "Move to the server", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Move pipeline-bot to the server?" });
  await expect(dlg).toContainText("Agents stay held until you allow them");
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(panel.getByRole("status")).toContainText("pipeline-bot is now homed on the server as baton/pipeline-bot");
  await expect(panel.getByTestId("home-warnings")).toContainText("branch main is not protected");
  await expect(where(page, "pipeline-bot")).toContainText("On the server");
  await expect(r.getByRole("button", { name: /Move|Copy|Stop/ })).toHaveCount(0);
});

test("while the Mac has not answered, the row says it is waiting for the Mac", async ({ page }) => {
  await page.goto(SLOW);
  const r = row(page, "pipeline-bot");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await expect(r.getByRole("button", { name: "Waiting for Mac…" })).toBeDisabled();
  await expect(r.getByTestId("placement-panel")).toHaveCount(0);
  await expect(r.getByTestId("home-preview")).toBeVisible({ timeout: 15_000 });
  await expect(r.getByRole("button", { name: "Waiting for Mac…" })).toHaveCount(0);
});

test("the confirmation shows the command state while the Mac applies the move", async ({ page }) => {
  await page.goto(SLOW);
  const r = row(page, "pipeline-bot");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await r.getByTestId("home-preview").waitFor({ timeout: 15_000 });
  await r.getByRole("button", { name: "Move to the server", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Move pipeline-bot to the server?" });
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(dlg.getByTestId("command-state")).toContainText("Move to the server queued for Mac");
  await expect(r.getByRole("status").first()).toContainText("is now homed on the server", { timeout: 15_000 });
});

test("a move the Mac refuses shows its reason and moves nothing", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "infra-bot");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  const panel = r.getByTestId("placement-panel");
  await expect(panel.getByRole("alert")).toContainText("uncommitted changes; commit or stash them first");
  await expect(panel.getByRole("button", { name: "Move to the server", exact: true })).toBeDisabled();
  await expect(where(page, "infra-bot")).toContainText("On the Mac only");
});

test("a check the Mac cannot run is an error, not a verdict", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "garden_planner");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await expect(r.getByTestId("placement-panel").getByRole("alert")).toContainText("git status failed");
  await expect(r.getByTestId("home-preview")).toHaveCount(0);
});

test("a move whose project changed after the preview is refused with the Mac's words", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "order-tracker");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await r.getByTestId("home-preview").waitFor();
  await r.getByRole("button", { name: "Move to the server", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Move order-tracker to the server?" });
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(dlg.getByRole("alert")).toContainText("the project changed since the preview; preview it again and confirm again");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(where(page, "order-tracker")).toContainText("On the Mac only");
});

test("a Work project the server knows by name can stop copying; there is no way to turn copying on", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "mobile-app");
  await expect(where(page, "mobile-app")).toContainText("details copied");
  await expect(r.getByRole("button", { name: "Copy details", exact: true })).toHaveCount(0);
  await expect(r.getByRole("button", { name: "Move to the server…" })).toHaveCount(0);
  await r.getByRole("button", { name: "Stop copying" }).click();
  // the Mac switched it off: the server now knows the project only by its pseudonym, with nothing to act on
  await expect(row(page, "mobile-app")).toHaveCount(0, { timeout: 15_000 });
  const pseudo = page.locator('[data-totals-only="true"]').filter({ hasText: /work-\d+/ });
  await expect(pseudo).toHaveCount(2, { timeout: 15_000 });
  await expect(pseudo.getByRole("button", { name: /Move to the server|Copy details|Stop copying|Change/ })).toHaveCount(0);
});

test("a project known only as work-N shows nothing actionable", async ({ page }) => {
  await page.goto(SERVER);
  const r = page.locator('[data-totals-only="true"]').first();
  await expect(r.getByTestId("placement")).toContainText("only totals reach the server");
  await expect(r.getByRole("button", { name: /Move to the server|Copy details|Stop copying|Change/ })).toHaveCount(0);
  await expect(r.getByTestId("project-select")).toHaveCount(0);
});

test("with the Mac offline the controls are gone and the row says why", async ({ page }) => {
  await page.goto(OFFLINE);
  const r = row(page, "pipeline-bot");
  await expect(r.getByTestId("placement-offline")).toContainText("Mac is offline: placement can be changed when it is back");
  await expect(r.getByRole("button", { name: /Move to the server|Copy details|Stop copying/ })).toHaveCount(0);
  await expect(r.getByTestId("project-select")).toHaveCount(0);
  // the server's own projects can still be selected for their agents (T-43), a Mac project cannot
  await expect(page.getByTestId("project-row").filter({ has: page.getByLabel("Select side-projects/timetable") })).toHaveCount(1);
  await expect(page.getByTestId("project-row").filter({ has: page.getByLabel("Select pipeline-bot") })).toHaveCount(0);
});

test("bulk from the server: every project ends with its own result, refusals and failures included", async ({ page }) => {
  await page.goto(SERVER);
  for (const n of ["pipeline-bot", "order-tracker", "infra-bot", "garden_planner"]) await page.getByRole("checkbox", { name: `Select ${n}` }).check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar).toContainText("4 selected");
  await bar.getByRole("button", { name: "Move 4 to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move 4 projects to the server?" });
  const items = dlg.getByTestId("bulk-names").getByRole("listitem");
  await expect(items.filter({ hasText: "pipeline-bot" })).toContainText("ready: pushes main");
  await expect(items.filter({ hasText: "order-tracker" })).toContainText("ready: pushes main");
  await expect(items.filter({ hasText: "infra-bot" })).toContainText("refused: uncommitted changes");
  await expect(items.filter({ hasText: "garden_planner" })).toContainText("failed: git status failed");
  await dlg.getByRole("button", { name: "Move 2 now" }).click();
  const res = page.getByTestId("bulk-results");
  // every selected project ends with a result: the checked-out ones are reported, not skipped silently
  await expect(res).toContainText("1 of 4 done, 3 not changed", { timeout: 20_000 });
  await expect(res.locator('li[data-status="ok"]')).toContainText("pipeline-bot");
  await expect(res.locator('li[data-status="refused"]')).toHaveCount(2);
  await expect(res.locator('li[data-status="refused"]').filter({ hasText: "infra-bot" })).toContainText("uncommitted changes");
  await expect(res.locator('li[data-status="refused"]').filter({ hasText: "order-tracker" })).toContainText("the project changed since the preview");
  await expect(res.locator('li[data-status="failed"]')).toContainText("garden_planner");
  await expect(where(page, "pipeline-bot")).toContainText("On the server");
  await expect(where(page, "order-tracker")).toContainText("On the Mac only");
});

test("bulk: stop copying for Work projects of the Mac", async ({ page }) => {
  await page.goto(SERVER);
  await page.getByRole("checkbox", { name: "Select mobile-app" }).check();
  await page.getByRole("checkbox", { name: "Select billing-service" }).check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar.getByRole("button", { name: /Copy details/ })).toHaveCount(0);
  await bar.getByRole("button", { name: "Stop copying for 2" }).click();
  await page.getByRole("dialog", { name: "Stop copying details for 2 projects?" }).getByRole("button", { name: "Stop copying" }).click();
  await expect(page.getByTestId("bulk-results")).toContainText("2 of 2 done", { timeout: 20_000 });
});

test("a move the Mac took shows as running, and its answer is found after the project's row is gone", async ({ page }) => {
  await page.goto(SERVER);
  const r = row(page, "pipeline-bot");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await r.getByTestId("home-preview").waitFor();
  await r.getByRole("button", { name: "Move to the server", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Move pipeline-bot to the server?" });
  await dlg.getByRole("button", { name: "Move now" }).click();
  // the Mac did it and withdrew the row before its ack reached the server: still not "expired", not a 404
  await expect(dlg.getByTestId("command-state")).toContainText("is running on Mac");
  await expect(r.getByRole("status").first()).toContainText("pipeline-bot is now homed on the server as baton/pipeline-bot", { timeout: 15_000 });
});

test("Stop waiting stops only the waiting and says the Mac may still do it", async ({ page }) => {
  await page.goto(SLOW);
  const r = row(page, "pipeline-bot");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  await expect(r.getByRole("button", { name: "Waiting for Mac…" })).toBeDisabled();
  await r.getByTestId("wait-cancel").click();
  await expect(r.getByRole("alert")).toContainText("Stopped waiting. The Mac may still carry it out");
  await expect(r.getByRole("button", { name: "Move to the server…" })).toBeEnabled();
  await expect(r.getByTestId("wait-cancel")).toHaveCount(0);
});

test("bulk: Stop waiting ends the project being waited on as failed and does not start the rest", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1&macdelay=2500#/projects");
  await page.getByRole("checkbox", { name: "Select mobile-app" }).check();
  await page.getByRole("checkbox", { name: "Select billing-service" }).check();
  await page.getByTestId("bulk-bar").getByRole("button", { name: "Stop copying for 2" }).click();
  await page.getByRole("dialog", { name: "Stop copying details for 2 projects?" }).getByRole("button", { name: "Stop copying" }).click();
  const res = page.getByTestId("bulk-results");
  // the first project is done; stop while the second is waiting
  await expect(res.getByTestId("bulk-waiting")).toContainText("mobile-app", { timeout: 15_000 });
  await res.getByTestId("wait-cancel").click();
  await expect(res).toContainText("1 of 2 done, 1 not changed");
  await expect(res.locator('li[data-status="ok"]')).toContainText("billing-service");
  await expect(res.locator('li[data-status="failed"]')).toContainText("Stopped waiting. The Mac may still carry it out");
});
