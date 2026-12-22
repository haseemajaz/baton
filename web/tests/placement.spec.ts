import { expect, test, type Page } from "@playwright/test";

// T-36: what lives on the Mac and what may be copied to the server, chosen from the Projects view.
// `sat=1` is the Mac's own Baton; in the server role the controls of Mac projects queue satellite
// commands (T-37, tests/placement-server.spec.ts). Mock mode.

const SAT = "/?mock=1&sat=1#/projects";
const SERVER = "/?mock=1&role=server&session=1#/projects";
const LOCAL = "/?mock=1#/projects";

const row = (page: Page, name: string) =>
  page.getByTestId("project-row").filter({ has: page.getByTestId("project-row-name").filter({ hasText: new RegExp(`^${name}(, open on the Board)?$`) }) });
const where = (page: Page, name: string) => row(page, name).getByTestId("placement");

test("every row says in plain words where the project lives", async ({ page }) => {
  await page.goto(SAT);
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  await expect(where(page, "baton")).toContainText("On the Mac only");
  await expect(where(page, "baton")).toHaveAttribute("data-placement", "mac");
  await expect(where(page, "acme-api")).toContainText("On the Mac \u2014 details copied to the server");
  await expect(where(page, "mobile-app")).toContainText("On the Mac \u2014 only totals reach the server");
});

test("the server role offers controls for Mac projects only, none for projects homed on the server (T-37)", async ({ page }) => {
  await page.goto(SERVER);
  await expect(where(page, "timetable")).toContainText("On the server");
  await expect(where(page, "order-tracker")).toContainText("On the Mac only");
  await expect(page.locator('[data-totals-only="true"]').getByTestId("placement")).toContainText("only totals reach the server");
  // a project homed on the server has nothing to change: the way back is not built
  await expect(row(page, "timetable").getByRole("button", { name: /Move|Copy details|Stop copying/ })).toHaveCount(0);
  // (its only bulk change is its agents, T-43: allow or hold; never a placement change)
  await expect(row(page, "timetable").getByTestId("project-select")).toHaveCount(1);
  await expect(row(page, "order-tracker").getByTestId("project-select")).toHaveCount(1);
  // a private Mac project can move, a Work one it uploads for can stop copying, and says where it changes
  await expect(row(page, "order-tracker").getByRole("button", { name: "Move to the server…" })).toBeVisible();
  await expect(row(page, "mobile-app").getByRole("button", { name: "Stop copying" })).toBeVisible();
  await expect(where(page, "order-tracker").getByText("On the Mac only")).toHaveAttribute("title", /Changes go through Mac/);
  // nothing turns copying on from here, and a pseudonym offers nothing at all
  await expect(page.getByRole("button", { name: "Copy details" })).toHaveCount(0);
  await expect(page.locator('[data-totals-only="true"]').getByRole("button", { name: /Move to the server|Copy details|Stop copying|Change/ })).toHaveCount(0);
  await expect(page.getByTestId("select-all")).toBeVisible();
});

test("the local role says no server is connected, offers no control and no placement filter", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(where(page, "baton")).toHaveText("On the Mac (no server connected)");
  await expect(where(page, "baton")).toHaveAttribute("data-placement", "mac");
  // a Work project copies nothing anywhere without a server
  await expect(where(page, "acme-api")).toHaveText(/On the Mac \(no server connected\)/);
  await expect(page.getByTestId("project-placement")).toHaveCount(0);
  await expect(page.getByRole("button", { name: /Move to the server|Copy details|Stop copying/ })).toHaveCount(0);
  await expect(page.getByTestId("project-select")).toHaveCount(0);
});

test("a Work project has no move control, and says why on hover and on focus", async ({ page }) => {
  await page.goto(SAT);
  const r = row(page, "mobile-app");
  await expect(r.getByRole("button", { name: /Move to the server/ })).toHaveCount(0);
  const why = r.getByTestId("no-move-why");
  const tip = r.getByRole("tooltip");
  await expect(tip).toBeHidden();
  await why.hover();
  await expect(tip).toBeVisible();
  await expect(tip).toContainText("Work projects never move to the server");
  await page.mouse.move(0, 0);
  await expect(tip).toBeHidden();
  await why.focus();
  await expect(tip).toBeVisible();
  await expect(why).toHaveAttribute("aria-describedby", (await tip.getAttribute("id")) ?? "");
});

test("a private project moves to the server: preview first, then one plain sentence", async ({ page }) => {
  await page.goto(SAT);
  const r = row(page, "baton");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  const panel = r.getByTestId("placement-panel");
  await expect(panel.getByTestId("home-preview")).toContainText("Branches pushed: main");
  await panel.getByRole("button", { name: "Move to the server", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Move baton to the server?" });
  await expect(dlg).toContainText("Agents stay held until you allow them");
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(panel.getByRole("status")).toContainText("baton is now homed on the server");
  await expect(panel.getByTestId("home-warnings")).toContainText("branch main is not protected");
  await expect(where(page, "baton")).toContainText("On the server");
  // the way back is not built: no control for a server-homed project
  await expect(r.getByRole("button", { name: /Move|Copy|Stop/ })).toHaveCount(0);
  await expect(r.getByTestId("project-select")).toHaveCount(0);
});

test("a refused move shows the reasons and cannot be confirmed", async ({ page }) => {
  await page.goto(SAT);
  const r = row(page, "website");
  await r.getByRole("button", { name: "Move to the server…" }).click();
  const panel = r.getByTestId("placement-panel");
  await expect(panel.getByRole("alert")).toContainText("a secret in the history of main");
  await expect(panel.getByRole("button", { name: "Move to the server", exact: true })).toBeDisabled();
  await panel.getByRole("button", { name: "Cancel" }).click();
  await expect(panel).toHaveCount(0);
});

test("copy details on and off for a Work project, with a confirmation for on", async ({ page }) => {
  await page.goto(SAT);
  const r = row(page, "mobile-app");
  await r.getByRole("button", { name: "Copy details", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Copy mobile-app's details to the server?" });
  await expect(dlg).toContainText("Code, diffs and file paths never leave this Mac");
  await dlg.getByRole("button", { name: "Copy details" }).click();
  await expect(where(page, "mobile-app")).toContainText("details copied to the server");
  await expect(r.getByRole("status")).toContainText("mobile-app: metadata uploads on");
  await r.getByRole("button", { name: "Stop copying" }).click();
  await expect(where(page, "mobile-app")).toContainText("only totals reach the server");
  await expect(r.getByRole("status")).toContainText("only totals leave this Mac");
});

test("the placement filter narrows the list, opens collapsed groups and says when it is empty", async ({ page }) => {
  await page.goto(SAT);
  const filter = page.getByTestId("project-placement");
  await expect(filter.locator("option")).toHaveText(["All", "On the Mac only", "On the server", "Details copied", "Totals only"]);
  await filter.selectOption("details");
  await expect(page.getByTestId("project-row")).toHaveCount(2);
  await expect(row(page, "acme-api")).toBeVisible();
  await expect(row(page, "mdm-mcp-server")).toBeVisible();
  await filter.selectOption("totals");
  await expect(page.getByTestId("project-row")).toHaveCount(5);
  await filter.selectOption("mac");
  await expect(page.getByTestId("project-row")).toHaveCount(8);
  await filter.selectOption("server");
  await expect(page.getByTestId("project-row")).toHaveCount(0);
  await expect(page.locator("p.empty")).toContainText("No project is on the server.");
  // it combines with the search
  await filter.selectOption("mac");
  await page.getByLabel("Search").fill("bot");
  await expect(page.getByTestId("project-row")).toHaveCount(2);
  // a group is not collapsible while a filter is on
  await expect(page.getByRole("button", { name: /Private/ })).toBeDisabled();
  await page.getByLabel("Search").fill("");
  await filter.selectOption("all");
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  await expect(page.getByRole("button", { name: /Private/ })).toBeEnabled();
});

test("the server role filters by placement too", async ({ page }) => {
  await page.goto(SERVER);
  await page.getByTestId("project-placement").selectOption("server");
  await expect(page.getByTestId("project-row").first()).toBeVisible();
  for (const p of await page.getByTestId("placement").all()) await expect(p).toHaveAttribute("data-placement", "server");
});

test("bulk: copy details for several Work projects, one confirmation naming each, a result per project", async ({ page }) => {
  await page.goto(SAT);
  await page.getByRole("checkbox", { name: "Select mobile-app" }).check();
  await page.getByRole("checkbox", { name: "Select log-viewer" }).check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar).toContainText("2 selected");
  await expect(bar.getByRole("button", { name: "Move" })).toHaveCount(0);
  await bar.getByRole("button", { name: "Copy details for 2 projects" }).click();
  const dlg = page.getByRole("dialog", { name: "Copy the details of 2 projects to the server?" });
  await expect(dlg).toContainText("Code, diffs and file paths never leave this Mac");
  const names = dlg.getByTestId("bulk-names").getByRole("listitem");
  await expect(names).toHaveText([/log-viewer/, /mobile-app/]);
  await dlg.getByRole("button", { name: "Copy details" }).click();
  const res = page.getByTestId("bulk-results");
  await expect(res).toContainText("2 of 2 done");
  await expect(res.locator('li[data-status="ok"]')).toHaveCount(2);
  await expect(where(page, "mobile-app")).toContainText("details copied");
  await expect(where(page, "log-viewer")).toContainText("details copied");
  // the changed projects leave the selection
  await expect(page.getByTestId("bulk-bar")).toHaveCount(0);
  await res.getByRole("button", { name: "Dismiss" }).click();
  await expect(res).toHaveCount(0);
});

test("bulk: stop copying for the ones that copy", async ({ page }) => {
  await page.goto(SAT);
  await page.getByRole("checkbox", { name: "Select acme-api" }).check();
  await page.getByRole("checkbox", { name: "Select mcp-servers/mdm-mcp-server" }).check();
  await page.getByTestId("bulk-bar").getByRole("button", { name: "Stop copying for 2" }).click();
  const dlg = page.getByRole("dialog", { name: "Stop copying details for 2 projects?" });
  await expect(dlg).toContainText("only totals reach the server from now on");
  await dlg.getByRole("button", { name: "Stop copying" }).click();
  await expect(page.getByTestId("bulk-results")).toContainText("2 of 2 done");
  await expect(where(page, "acme-api")).toContainText("only totals");
});

test("bulk: a move with a mixed result shows every project, refused ones with the reason, none silent", async ({ page }) => {
  await page.goto(SAT);
  for (const n of ["website", "pipeline-bot", "infra-bot"]) await page.getByRole("checkbox", { name: `Select ${n}` }).check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar).toContainText("3 selected");
  await bar.getByRole("button", { name: "Move 3 to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move 3 projects to the server?" });
  // one confirmation lists every project and what its check says
  const items = dlg.getByTestId("bulk-names").getByRole("listitem");
  await expect(items).toHaveCount(3);
  await expect(items.filter({ hasText: "website" })).toContainText("refused: gitleaks: a secret in the history of main");
  await expect(items.filter({ hasText: "pipeline-bot" })).toContainText("ready: pushes main");
  await expect(items.filter({ hasText: "infra-bot" })).toContainText("ready: pushes main");
  await expect(dlg).toContainText("A project whose check is refused or fails is left untouched");
  await dlg.getByRole("button", { name: "Move 2 now" }).click();
  const res = page.getByTestId("bulk-results");
  await expect(res).toContainText("2 of 3 done, 1 not changed");
  await expect(res.locator('li[data-status="ok"]')).toHaveCount(2);
  const refused = res.locator('li[data-status="refused"]');
  await expect(refused).toHaveCount(1);
  await expect(refused).toContainText("website");
  await expect(refused).toContainText("a secret in the history of main");
  // a move's manual follow-up (protect main in Forgejo) shows under its project
  await expect(res.locator('li[data-status="ok"]').filter({ hasText: "pipeline-bot" })).toContainText("branch main is not protected");
  await expect(where(page, "pipeline-bot")).toContainText("On the server");
  await expect(where(page, "infra-bot")).toContainText("On the server");
  await expect(where(page, "website")).toContainText("On the Mac only");
  // the refused one stays selected for another try
  await expect(page.getByTestId("bulk-bar")).toContainText("1 selected");
});

test("bulk: a selection of both kinds offers one action per kind", async ({ page }) => {
  await page.goto(SAT);
  await page.getByRole("checkbox", { name: "Select baton" }).check();
  await page.getByRole("checkbox", { name: "Select knowledge-base" }).check();
  await page.getByRole("checkbox", { name: "Select mobile-app" }).check();
  await page.getByRole("checkbox", { name: "Select acme-api" }).check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar.getByRole("button")).toHaveText(["Copy details for 1 project", "Stop copying for 1", "Move 2 to the server", "Clear selection"]);
  await bar.getByRole("button", { name: "Move 2 to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move 2 projects to the server?" });
  await expect(dlg.getByTestId("bulk-names").getByRole("listitem")).toHaveCount(2);
  await expect(dlg.getByTestId("bulk-names")).not.toContainText("mobile-app");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await bar.getByRole("button", { name: "Clear selection" }).click();
  await expect(bar).toHaveCount(0);
});

test("select all shown follows the filter, and a hidden selected row is not in the action", async ({ page }) => {
  await page.goto(SAT);
  await page.getByTestId("project-placement").selectOption("totals");
  await page.getByTestId("select-all").click();
  await expect(page.getByTestId("bulk-bar")).toContainText("5 selected");
  await expect(page.getByTestId("select-all")).toHaveText("Deselect all shown");
  await page.getByTestId("project-placement").selectOption("details");
  await expect(page.getByTestId("bulk-bar")).toHaveCount(0); // none of the 5 is in view
  await page.getByTestId("project-placement").selectOption("totals");
  await page.getByTestId("select-all").click();
  await expect(page.getByTestId("bulk-bar")).toHaveCount(0);
});

test("a row that offers no change has no checkbox", async ({ page }) => {
  await page.goto(SAT);
  await row(page, "pipeline-bot").getByRole("button", { name: "Move to the server…" }).click();
  await row(page, "pipeline-bot").getByRole("button", { name: "Move to the server", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Move now" }).click();
  await expect(where(page, "pipeline-bot")).toContainText("On the server");
  await expect(row(page, "pipeline-bot").getByTestId("project-select")).toHaveCount(0);
});

test("select all shown skips rows in collapsed groups, and they stay out of the action", async ({ page }) => {
  await page.goto(SAT);
  await page.getByRole("button", { name: /side-projects/ }).click(); // timetable and village-site are hidden
  await expect(page.getByTestId("select-all")).toHaveText("Select all shown (13)");
  await page.getByTestId("select-all").click();
  await expect(page.getByTestId("bulk-bar")).toContainText("13 selected");
  await page.getByRole("button", { name: /side-projects/ }).click(); // open again: the two were never selected
  await expect(row(page, "timetable").getByTestId("project-select")).not.toBeChecked();
  await expect(page.getByTestId("bulk-bar")).toContainText("13 selected");
  await expect(page.getByTestId("select-all")).toHaveText("Select all shown (15)");
  // collapsing a group with a selected row takes it out of the action
  await row(page, "timetable").getByTestId("project-select").check();
  await expect(page.getByTestId("bulk-bar")).toContainText("14 selected");
  await page.getByRole("button", { name: /side-projects/ }).click();
  await expect(page.getByTestId("bulk-bar")).toContainText("13 selected");
});

test("a check that cannot run is reported as failed, not refused, and the move leaves the project alone", async ({ page }) => {
  await page.goto(SAT);
  await page.getByRole("checkbox", { name: "Select tools/baton-kit" }).check();
  await page.getByRole("checkbox", { name: "Select infra" }).check();
  await page.getByTestId("bulk-bar").getByRole("button", { name: "Move 2 to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move 2 projects to the server?" });
  const kit = dlg.getByTestId("bulk-names").getByRole("listitem").filter({ hasText: "tools/baton-kit" });
  await expect(kit).toContainText("failed: the server did not answer");
  await expect(kit).not.toContainText("refused");
  await dlg.getByRole("button", { name: "Move 1 now" }).click();
  const res = page.getByTestId("bulk-results");
  await expect(res).toContainText("1 of 2 done, 1 not changed");
  await expect(res.locator('li[data-status="failed"]')).toContainText("tools/baton-kit");
  await expect(res.locator('li[data-status="refused"]')).toHaveCount(0);
  await expect(where(page, "baton-kit")).toContainText("On the Mac only");
});

test("text in a confirmation dialog can be selected (the row's click-through does not reach it)", async ({ page }) => {
  await page.goto(SAT);
  await row(page, "mobile-app").getByRole("button", { name: "Copy details", exact: true }).click();
  const dlg = page.getByRole("dialog", { name: "Copy mobile-app's details to the server?" });
  expect(await dlg.locator("p.confirm__sentence").evaluate((el) => getComputedStyle(el).pointerEvents)).toBe("auto");
  await dlg.locator("p.confirm__sentence").selectText();
  expect(await page.evaluate(() => window.getSelection()?.toString() ?? "")).toContain("never leave this Mac");
});
