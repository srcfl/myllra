// Run through `npm run e2e`, which starts a Myllra server and the gateway first (pwa/acceptance).
import { defineConfig, devices } from "@playwright/test";

// The whole Chromium, as the smaller headless one has no notifications; or the one in CHROMIUM.
const browser = process.env.CHROMIUM ? { launchOptions: { executablePath: process.env.CHROMIUM } } : { channel: "chromium" };

export default defineConfig({
  testDir: "e2e",
  timeout: 30_000,
  // They share one server, and what one says another would see.
  workers: 1,
  forbidOnly: !!process.env.CI,
  reporter: [["list"]],
  use: { baseURL: process.env.APP_URL, trace: "retain-on-failure", ...browser },
  projects: [
    { name: "phone", use: { ...devices["Pixel 7"] } },
    { name: "desktop", use: { ...devices["Desktop Chrome"], viewport: { width: 1280, height: 800 } } },
  ],
});
