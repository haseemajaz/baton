import { expect, test, type Page } from "@playwright/test";

// Stage 3 (server role) screens, in mock mode. `?role=server` mimics a server-role instance,
// `&session=1` starts signed in; without `role` the mock is a local-role server (see mock.ts).

const SERVER = "/?mock=1&role=server&session=1";

/** A browser without a real authenticator: navigator.credentials.get answers with a fake assertion. */
async function stubPasskey(page: Page) {
  await page.addInitScript(() => {
    const buf = (s: string) => new TextEncoder().encode(s).buffer;
    Object.defineProperty(navigator, "credentials", {
      configurable: true,
      value: {
        get: async () => ({
          id: "pk-1",
          rawId: buf("pk-1"),
          type: "public-key",
          authenticatorAttachment: "platform",
          getClientExtensionResults: () => ({}),
          response: { authenticatorData: buf("ad"), clientDataJSON: buf("cd"), signature: buf("sig"), userHandle: null },
        }),
      },
    });
  });
}

test("without Cloudflare Access the login offers a passkey and a recovery code only (T-54)", async ({ page }) => {
  await page.goto("/?mock=1&role=server&identity=passkey");
  const login = page.getByTestId("login");
  await expect(login).toBeVisible();
  await expect(login.getByTestId("login-intro")).toHaveText("Sign in with your passkey.");
  await expect(login.getByRole("button", { name: "Sign in with passkey" })).toBeVisible();
  await login.getByRole("button", { name: "Use a code" }).click();
  await expect(login.getByLabel("Recovery code", { exact: true })).toBeVisible();
  // six digits are not sent as an authenticator code: they are tried as a recovery code and fail
  await login.getByLabel("Recovery code", { exact: true }).fill("123456");
  await login.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page.getByTestId("login")).toBeVisible();
  await login.getByLabel("Recovery code", { exact: true }).fill("abcd-efgh-ijkl");
  await login.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page.getByTestId("login")).toHaveCount(0);
});

test("login shows passkey and code", async ({ page }) => {
  await page.goto("/?mock=1&role=server");
  const login = page.getByTestId("login");
  await expect(login).toBeVisible();
  await expect(login.getByRole("heading", { name: "Sign in to Baton" })).toBeVisible();
  await expect(login.getByRole("button", { name: "Sign in with passkey" })).toBeVisible();
  await login.getByRole("button", { name: "Use a code" }).click();
  await expect(login.getByLabel("Authenticator code or recovery code")).toBeVisible();
  // the app itself is not rendered behind the login
  await expect(page.getByRole("navigation", { name: "Sections" })).toHaveCount(0);
});

test("passkey sign-in opens the app", async ({ page }) => {
  await stubPasskey(page);
  await page.goto("/?mock=1&role=server");
  await page.getByRole("button", { name: "Sign in with passkey" }).click();
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
  await expect(page.getByTestId("login")).toHaveCount(0);
});

test("a wrong code is refused, the fifth failure locks, a good code signs in", async ({ page }) => {
  await page.goto("/?mock=1&role=server");
  await page.getByRole("button", { name: "Use a code" }).click();
  const field = page.getByLabel("Authenticator code or recovery code");
  for (let i = 0; i < 4; i++) {
    await field.fill("000000");
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
    await expect(page.getByRole("alert")).toContainText("did not work");
  }
  await field.fill("000000");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page.getByTestId("login-locked")).toContainText("locked for 15 min");
  await expect(page.getByRole("button", { name: "Sign in with passkey" })).toBeDisabled();
  await expect(field).toBeDisabled();
});

test("a recovery code signs in", async ({ page }) => {
  await page.goto("/?mock=1&role=server");
  await page.getByRole("button", { name: "Use a code" }).click();
  await page.getByLabel("Authenticator code or recovery code").fill("abcd-efgh-ijkl");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
});

test("an expired session returns to login on the next API call", async ({ page }) => {
  await page.goto(`${SERVER}&expire=1500#/network`);
  await expect(page.getByRole("heading", { name: "Today", level: 1 })).toBeVisible();
  await page.waitForTimeout(1800);
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Tasks" }).click();
  await expect(page.getByTestId("login")).toBeVisible();
});

test("connectors show status; secrets only in write-only password fields", async ({ page }) => {
  await page.goto(`${SERVER}#/settings`);
  const section = page.getByTestId("connectors");
  await expect(section.getByRole("heading", { name: "Connectors" })).toBeVisible();
  const cards = section.getByTestId("connector-card");
  expect(await cards.count()).toBeGreaterThanOrEqual(8);

  await expect(page.getByRole("article", { name: "forgejo connector" }).getByTestId("connector-status")).toHaveText("OK");
  await expect(page.getByRole("article", { name: "codex connector" }).getByTestId("connector-status")).toHaveText("Failing");
  const telegram = page.getByRole("article", { name: "telegram connector" });
  await expect(telegram.getByTestId("connector-status")).toHaveText("Not set up");
  // Codex logs in on a terminal: its card shows the commands, no paste field.
  const codex = page.getByRole("article", { name: "codex connector" });
  await expect(codex.getByTestId("connector-login")).toContainText("codex login --device-auth");
  await expect(codex.getByTestId("secret-input")).toHaveCount(0);
  // Every secret field is a password field (never echoed) and starts empty.
  const secretInputs = section.getByTestId("secret-input");
  expect(await secretInputs.count()).toBeGreaterThanOrEqual(5);
  for (const el of await secretInputs.all()) {
    await expect(el).toHaveAttribute("type", "password");
    await expect(el).toHaveValue("");
  }
  // Non-secret inputs inside the section are never password-named settings.
  await expect(section.locator('input[name*="token" i], input[name*="secret" i]')).toHaveCount(0);

  await expect(telegram).toContainText("Never checked");
  await telegram.getByTestId("connector-test").click();
  await expect(telegram).toContainText("Checked just now");
});

test("devices can be revoked after a confirmation", async ({ page }) => {
  await page.goto(`${SERVER}#/settings`);
  const devices = page.getByTestId("devices");
  const row = devices.getByTestId("device-row").filter({ hasText: "Mac" });
  await expect(row.getByTestId("device-online")).toHaveText("Online");
  await row.getByRole("button", { name: "Revoke Mac" }).click();
  const dlg = page.getByRole("dialog", { name: "Revoke Mac?" });
  await expect(dlg).toContainText("device token stops working at once");
  await dlg.getByRole("button", { name: "Revoke Mac" }).click();
  await expect(row.getByText("Revoked")).toBeVisible();
});


test("security lists passkeys, shows new recovery codes once and signs out everywhere", async ({ page }) => {
  await page.goto(`${SERVER}#/settings`);
  const sec = page.getByTestId("security");
  await expect(sec.getByTestId("passkey-row")).toHaveCount(2);
  await expect(sec.getByTestId("recovery-left")).toHaveText("10");

  await sec.getByRole("button", { name: "Regenerate recovery codes" }).click();
  await sec.getByRole("button", { name: /Confirm: replace all codes/ }).click();
  const codes = sec.getByTestId("recovery-codes");
  await expect(codes.locator("li")).toHaveCount(10);
  await codes.getByRole("button", { name: "I saved them" }).click();
  await expect(codes).toHaveCount(0);

  await sec.getByRole("button", { name: "Sign out everywhere" }).click();
  await sec.getByRole("button", { name: /Confirm: sign out everywhere/ }).click();
  await expect(page.getByTestId("login")).toBeVisible();
});

test("project shows home and sync", async ({ page }) => {
  await page.goto(`${SERVER}#/network`);
  const cards = page.getByTestId("project-card");
  await expect(cards.first()).toBeVisible();
  await expect(cards.filter({ hasText: "baton" }).first().getByTestId("home-badge")).toHaveText(/Server/);
  await expect(cards.filter({ hasText: "acme-api" }).first().getByTestId("home-badge")).toHaveText(/Mac/);

  await page.goto(`${SERVER}#/board?project=baton`);
  const detail = page.getByTestId("project-detail");
  await expect(detail.getByTestId("home-badge")).toHaveText(/Server/);
  await expect(detail.getByTestId("sync-state")).toContainText("In sync");

  await page.goto(`${SERVER}#/board?project=knowledge-base`);
  await expect(page.getByTestId("sync-state")).toContainText("2 ahead");

  await page.goto(`${SERVER}#/board?project=website`);
  await expect(page.getByTestId("sync-state")).toContainText("Sync paused: main moved on the Mac");

  await page.goto(`${SERVER}#/board?project=billing-service`);
  await expect(page.getByTestId("project-detail").getByTestId("home-badge")).toHaveText(/Mac/);
  await expect(page.getByTestId("sync-state")).toHaveCount(0);
  await expect(page.getByTestId("upload-note")).toContainText("Only totals");
});

test("a moved project's agents stay held until allowed in the browser", async ({ page }) => {
  await page.goto(`${SERVER}#/board?project=knowledge-base`);
  const hold = page.getByTestId("agents-hold");
  await expect(hold).toContainText("Agents held");
  await hold.getByRole("button", { name: "Allow agents" }).click();
  await expect(hold).toContainText("Agents allowed");
  await hold.getByRole("button", { name: "Hold agents" }).click();
  await expect(hold).toContainText("Agents held");

  await page.goto(`${SERVER}#/board?project=billing-service`);
  await expect(page.getByTestId("project-detail")).toBeVisible();
  await expect(page.getByTestId("agents-hold")).toHaveCount(0);
});

test("agent card shows source", async ({ page }) => {
  await page.goto(`${SERVER}#/agents`);
  const cards = page.getByTestId("agent-card");
  await expect(cards.first()).toBeVisible();
  const sources = await cards.getByTestId("agent-source").evaluateAll((els) => els.map((e) => e.getAttribute("data-source")));
  expect(new Set(sources)).toEqual(new Set(["vm", "mac", "dispatch"]));
});

test("health strip adds Forgejo, Syncthing and Satellites for the server role", async ({ page }) => {
  await page.goto(`${SERVER}#/agents`);
  const health = page.getByRole("list", { name: "System health" });
  await expect(health.getByText("Hooks")).toBeVisible();
  await expect(health.getByText("Forgejo sync")).toBeVisible();
  await expect(health.getByText("Syncthing")).toBeVisible();
  await expect(health.getByText("Satellites")).toBeVisible();
});

test("health strip shows an open problem, and none when healthy", async ({ page }) => {
  await page.goto(`${SERVER}&alert=1#/agents`);
  const health = page.getByRole("list", { name: "System health" });
  await expect(health.getByText("Problem")).toBeVisible();
  await expect(health.getByText("disk /srv is 91% full")).toBeVisible();
  await page.goto(`${SERVER}#/agents`);
  await expect(page.getByTestId("agent-card").first()).toBeVisible();
  await expect(page.getByRole("list", { name: "System health" }).getByText("Problem")).toHaveCount(0);
});

test("local role shows no login and no Connectors section", async ({ page }) => {
  await page.goto("/?mock=1#/settings");
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
  await expect(page.getByTestId("login")).toHaveCount(0);
  // wait for the local sections to load, then check the server ones never appeared
  await expect(page.getByRole("heading", { name: "Gate policy" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Agent dispatch" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Connectors" })).toHaveCount(0);
  await expect(page.getByTestId("devices")).toHaveCount(0);
  await expect(page.getByTestId("security")).toHaveCount(0);

  await page.goto("/?mock=1#/network");
  await expect(page.getByTestId("project-card").first()).toBeVisible();
  await expect(page.getByTestId("home-badge")).toHaveCount(0);
  await page.goto("/?mock=1#/agents");
  await expect(page.getByTestId("agent-card").first()).toBeVisible();
  await expect(page.getByTestId("agent-source")).toHaveCount(0);
  await expect(page.getByRole("list", { name: "System health" }).getByText("Forgejo sync")).toHaveCount(0);
});

test("without Cloudflare Access, wrong recovery codes lock only the code form: the passkey still signs in (T-54)", async ({ page }) => {
  await stubPasskey(page);
  await page.goto("/?mock=1&role=server&identity=passkey");
  await page.getByRole("button", { name: "Use a code" }).click();
  const field = page.getByLabel("Recovery code", { exact: true });
  for (let i = 0; i < 5; i++) {
    await field.fill("aaaa-bbbb-cccc");
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
  }
  await expect(page.getByTestId("login-locked")).toContainText(
    "your passkey still works",
  );
  await expect(field).toBeDisabled();
  const pk = page.getByRole("button", { name: "Sign in with passkey" });
  await expect(pk).toBeEnabled();
  await pk.click();
  await expect(
    page.getByRole("navigation", { name: "Sections" }),
  ).toBeVisible();
});
