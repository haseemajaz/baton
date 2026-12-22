import { defineConfig, devices } from "@playwright/test";

// BATON_PW_PORT: another port for the mock UI when 7421 is taken (a second checkout or session).
const PORT = process.env.BATON_PW_PORT ?? "7421";

export default defineConfig({
  testDir: "./tests",
  timeout: 30_000,
  fullyParallel: false,
  workers: 1,
  reporter: [["list"]],
  use: {
    baseURL: `http://127.0.0.1:${PORT}`,
    viewport: { width: 1440, height: 900 },
    trace: "retain-on-failure",
  },
  projects: [
    {
      name: "chromium",
      testIgnore: /mobile\.spec\.ts/,
      use: { ...devices["Desktop Chrome"], viewport: { width: 1440, height: 900 } },
    },
    // Phone layout (T-16). Only Chromium is installed, so a Chromium phone profile stands in for
    // iPhone WebKit; the 390x844 viewport matches an iPhone 13.
    {
      name: "mobile",
      testMatch: /mobile\.spec\.ts/,
      use: { ...devices["Pixel 7"], viewport: { width: 390, height: 844 } },
    },
  ],
  webServer: {
    command: `npx vite --host 127.0.0.1 --port ${PORT} --strictPort`,
    url: `http://127.0.0.1:${PORT}`,
    env: { VITE_MOCK: "1" },
    reuseExistingServer: false,
    timeout: 60_000,
  },
});
