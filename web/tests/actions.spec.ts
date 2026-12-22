import { expect, test } from "@playwright/test";

// Visible actions (T-14): Retry for Blocked agent items, home move with preview and confirm,
// and the upload switch of a work project. `sat=1` is the Mac's own UI in the satellite role.

test("a blocked agent item shows the agent's last message and a Retry button", async ({ page }) => {
  await page.goto("/?mock=1#/board?project=billing-service");
  const card = page.locator(".bcard").filter({ hasText: "Rack label templates" });
  await expect(card).toContainText("Agent: I could not find where label sizes are configured");
  await card.getByRole("button", { name: "Retry T-14 with an agent" }).click();
  await expect(card.getByTestId("run-retry-note")).toContainText("Second attempt");
  // a human-owned blocked item gets no Retry
  const human = page.locator(".bcard").filter({ hasText: "Nightly database backup" });
  await expect(human.getByRole("button", { name: /Retry/ })).toHaveCount(0);
});

test("home move: preview first, then a confirmation that says what happens", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/board?project=baton");
  const strip = page.getByTestId("project-detail");
  await strip.getByTestId("home-preview-open").click();
  const preview = strip.getByTestId("home-preview");
  await expect(preview).toContainText("Branches pushed: main");
  await preview.getByRole("button", { name: "Move to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move baton to the server?" });
  await expect(dlg).toContainText("Agents stay held until you allow them");
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(strip.getByRole("status")).toContainText("baton is now homed on the server");
  // the new repo has no branch protection and the bot cannot set it: the exact manual step shows
  await expect(strip.getByTestId("home-warnings")).toContainText("branch main is not protected");
  await expect(strip.getByTestId("home-warnings")).toContainText("Settings > Branches > add a rule for main and turn off force push and deletion");
  await expect(strip.getByTestId("home-move-note")).toContainText("already homed on the server");
});

test("home move: a project whose remote is in an adopted org adopts that repo, or creates a new one on request", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/board?project=knowledge-base");
  const strip = page.getByTestId("project-detail");
  await strip.getByTestId("home-preview-open").click();
  const preview = strip.getByTestId("home-preview");
  await expect(preview.getByTestId("home-adopt")).toContainText("Adopts the existing repo home/knowledge-base");
  await expect(preview.getByTestId("home-adopt")).toContainText("nothing is created");
  // the other choice: a new repo, then back to the existing one
  await preview.getByTestId("home-create-instead").click();
  await expect(preview.getByTestId("home-adopt")).toHaveCount(0);
  await expect(preview.getByTestId("home-create")).toContainText("Creates a new repo");
  await preview.getByRole("button", { name: "Use the existing repo" }).click();
  await expect(preview.getByTestId("home-adopt")).toBeVisible();
  await preview.getByRole("button", { name: "Move to the server" }).click();
  const dlg = page.getByRole("dialog", { name: "Move knowledge-base to the server?" });
  await expect(dlg).toContainText("existing repo home/knowledge-base");
  await expect(dlg).toContainText("never forces");
  await dlg.getByRole("button", { name: "Move now" }).click();
  await expect(strip.getByRole("status")).toContainText("knowledge-base is now homed on the server as home/knowledge-base");
  await expect(strip.getByTestId("home-warnings")).toHaveCount(0);
});

test("the server shows the Forgejo repo of a server-homed project, adopted or created", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board?project=website");
  await expect(page.getByTestId("project-repo")).toContainText("labs/website");
  await page.goto("/?mock=1&role=server&session=1#/board?project=baton");
  await expect(page.getByTestId("project-repo")).toContainText("baton/baton");
});

test("work project: uploads turn on only after a confirmation, off at once", async ({ page }) => {
  await page.goto("/?mock=1&sat=1#/board?project=billing-service");
  const strip = page.getByTestId("project-detail");
  await expect(strip.getByTestId("home-preview-open")).toHaveCount(0);
  await strip.getByRole("button", { name: "Turn uploads on" }).click();
  const dlg = page.getByRole("dialog", { name: /Upload billing-service's metadata/ });
  await expect(dlg).toContainText("Code, diffs and file paths never leave this Mac");
  await dlg.getByRole("button", { name: "Turn uploads on" }).click();
  await expect(strip.getByRole("status")).toContainText("metadata uploads on");
  await strip.getByTestId("upload-toggle").click();
  await expect(strip.getByRole("status")).toContainText("uploads off");
});

test("the server shows where a home move starts instead of a button", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board?project=billing-service");
  await expect(page.getByTestId("project-detail")).toBeVisible();
  await expect(page.getByTestId("home-preview-open")).toHaveCount(0);
});
