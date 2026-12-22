import { expect, test, type Page } from "@playwright/test";

// T-49: "Adopt from Forgejo" in the Projects view (server role): an existing repo with no Mac copy,
// its default branch as the base. Mock mode: acme/shop (default server-production-state),
// labs/website (default dev), acme/locked-line (the bot may not push to its protected default).

const SERVER = "/?mock=1&role=server&session=1#/projects";

const open = async (page: Page) => {
  await page.getByRole("button", { name: "Adopt from Forgejo" }).click();
  return page.getByRole("dialog", { name: "Adopt an existing Forgejo repo?" });
};

const check = async (dlg: ReturnType<Page["getByRole"]>, repo: string) => {
  await dlg.getByTestId("adopt-repo").fill(repo);
  await dlg.getByTestId("adopt-check").click();
};

test("the server role offers the adopt action; the local role does not", async ({ page }) => {
  await page.goto(SERVER);
  await expect(page.getByRole("button", { name: "Adopt from Forgejo" })).toBeVisible();
  await page.goto("/?mock=1#/projects");
  await expect(page.getByRole("heading", { name: "Projects", level: 1 })).toBeVisible();
  await expect(page.getByRole("button", { name: "Adopt from Forgejo" })).toHaveCount(0);
});

test("a preview names the default branch as the base and Adopt waits for it", async ({ page }) => {
  await page.goto(SERVER);
  const dlg = await open(page);
  await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeDisabled();
  await check(dlg, "acme/shop");
  await expect(dlg.getByTestId("adopt-base")).toHaveText("server-production-state");
  await expect(dlg.getByTestId("adopt-backlog")).toContainText("Baton creates it as its first commit on the base branch");
  await expect(dlg).toContainText("Baton pushes one commit adding BACKLOG.md to server-production-state; no branch or repo is created, renamed or deleted");
  await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeEnabled();
  // a changed input makes the preview stale
  await dlg.getByTestId("adopt-repo").fill("labs/website");
  await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeDisabled();
  await expect(dlg).toContainText("check again");
  await dlg.getByTestId("adopt-check").click();
  await expect(dlg.getByTestId("adopt-base")).toHaveText("dev");
});

test("adopting adds a held project and says which branch it works on", async ({ page }) => {
  await page.goto(SERVER);
  const dlg = await open(page);
  await check(dlg, "acme/shop");
  await dlg.getByRole("button", { name: "Adopt", exact: true }).click();
  await expect(page.getByTestId("adopt-done")).toContainText("acme/shop");
  await expect(page.getByTestId("adopt-done")).toContainText("server-production-state");
  await expect(page.getByTestId("project-row").filter({ hasText: "shop" })).toHaveCount(1);
  // adopted again: refused as already homed
  const again = await open(page);
  await check(again, "acme/shop");
  await expect(again.getByTestId("adopt-refusal")).toContainText("already homed");
  await expect(again.getByRole("button", { name: "Adopt", exact: true })).toBeDisabled();
});

test("a protected default branch the bot may not push to is said in plain words", async ({ page }) => {
  await page.goto(SERVER);
  const dlg = await open(page);
  await check(dlg, "acme/locked-line");
  await expect(dlg.getByTestId("adopt-base")).toHaveText("release");
  await expect(dlg.getByTestId("adopt-backlog")).toContainText("nothing is pushed");
  await expect(dlg.getByTestId("adopt-warning")).toContainText("cannot push to release");
});

// The confirm sentence follows the preview's BACKLOG.md plan: what, if anything, reaches Forgejo.
test("the confirm sentence says exactly what is pushed, per BACKLOG.md plan", async ({ page }) => {
  await page.goto(SERVER);
  const dlg = await open(page);
  // before any check: no promise about pushes
  await expect(dlg).toContainText("Check the repo first to see exactly what is pushed");
  await check(dlg, "acme/shop"); // create
  await expect(dlg).toContainText("Baton pushes one commit adding BACKLOG.md to server-production-state; no branch or repo is created, renamed or deleted.");
  await dlg.getByTestId("adopt-repo").fill("labs/website"); // present
  await dlg.getByTestId("adopt-check").click();
  await expect(dlg).toContainText("Nothing is pushed: BACKLOG.md is already on dev; no branch or repo is created, renamed or deleted.");
  await expect(dlg).not.toContainText("Baton pushes one commit");
  await dlg.getByTestId("adopt-repo").fill("acme/locked-line"); // local
  await dlg.getByTestId("adopt-check").click();
  await expect(dlg).toContainText("Nothing is pushed: BACKLOG.md and Baton's bookkeeping commits stay on the VM, because the bot cannot push to release.");
  await expect(dlg).toContainText('The sync will say "the bot cannot push to release"');
  await expect(dlg).toContainText("agent branches carry the local BACKLOG.md commit");
  await expect(dlg).not.toContainText("Baton pushes one commit");
  await expect(dlg.getByTestId("adopt-warning")).toContainText("stay local on the VM");
});

test("a pending move from the Mac blocks the adoption until it is cancelled; a stale one is replaced", async ({ page }) => {
  await page.goto(SERVER);
  const pending = page.getByTestId("pending-moves");
  await expect(pending.getByTestId("pending-move")).toHaveCount(3);
  // a move the server is cloning right now has no Cancel button
  await expect(pending.getByTestId("pending-cloning")).toContainText("cloning it now; try again in a few minutes");
  await expect(page.getByRole("button", { name: "Cancel the pending move of acme/cloning-now" })).toHaveCount(0);
  await expect(pending).toContainText("acme/half-moved");
  await expect(pending).toContainText("stale: an adoption or a new move replaces it");
  let dlg = await open(page);
  await check(dlg, "acme/half-moved");
  await expect(dlg.getByTestId("adopt-refusal")).toContainText("is pending");
  await expect(dlg.getByTestId("adopt-refusal")).toContainText("baton home cancel acme/half-moved");
  await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeDisabled();
  await dlg.getByRole("button", { name: "Cancel", exact: true }).click();
  // Cancel the pending move in the list: one plain sentence, then it is gone
  await page.getByRole("button", { name: "Cancel the pending move of acme/half-moved" }).click();
  const confirm = page.getByRole("dialog", { name: "Cancel the pending move of acme/half-moved?" });
  await expect(confirm).toContainText("nothing in Forgejo changes");
  await confirm.getByRole("button", { name: "Cancel move", exact: true }).click();
  await expect(pending.getByTestId("pending-move")).toHaveCount(2);
  dlg = await open(page);
  await check(dlg, "acme/half-moved");
  await expect(dlg.getByTestId("adopt-base")).toHaveText("main");
  await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeEnabled();
  await dlg.getByRole("button", { name: "Cancel", exact: true }).click();
  // The stale move of another repo does not block: the adoption replaces it.
  dlg = await open(page);
  await check(dlg, "labs/old-move");
  await expect(dlg.getByTestId("adopt-refusal")).toHaveCount(0);
  await expect(dlg).toContainText("replace the stale home move");
  await dlg.getByRole("button", { name: "Adopt", exact: true }).click();
  await expect(page.getByTestId("adopt-done")).toContainText("labs/old-move");
  // only the move the server is cloning is left
  await expect(page.getByTestId("pending-move")).toHaveCount(1);
  await expect(page.getByTestId("pending-move")).toContainText("acme/cloning-now");
});

for (const [repo, why] of [
  ["work/intune", "mentions Work"],
  ["other/widget", "not server.forgejo_owner or in server.forgejo_adopt_owners"],
  ["acme/missing", "does not exist in Forgejo"],
  ["labs/read-only", "no push permission"],
  ["not-a-repo", "not <owner>/<repo name>"],
] as const) {
  test(`refuses ${repo}`, async ({ page }) => {
    await page.goto(SERVER);
    const dlg = await open(page);
    await check(dlg, repo);
    await expect(dlg.getByTestId("adopt-refusal")).toContainText(why);
    await expect(dlg.getByRole("button", { name: "Adopt", exact: true })).toBeDisabled();
  });
}

test("a session without a passkey can preview but is refused when it adopts", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1&nopasskey=1#/projects");
  const dlg = await open(page);
  await check(dlg, "labs/website");
  await expect(dlg.getByTestId("adopt-base")).toHaveText("dev");
  await dlg.getByRole("button", { name: "Adopt", exact: true }).click();
  await expect(dlg.getByRole("alert")).toContainText("needs a session signed in with a passkey");
  await expect(page.getByTestId("adopt-done")).toHaveCount(0);
});

test("the Board strip shows the base branch of a server-homed project", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board?project=website");
  await expect(page.getByTestId("project-base-branch")).toHaveText("dev");
  await page.goto("/?mock=1&role=server&session=1#/board?project=baton");
  await expect(page.getByTestId("project-base-branch")).toHaveText("main");
});
