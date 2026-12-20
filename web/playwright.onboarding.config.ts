import { defineConfig, devices } from "@playwright/test";

// No screenshots, transcripts, or browser traces can become CI artifacts for
// this scenario, including when an assertion aborts a consent flow.
export default defineConfig({
  testDir: "tests-compose",
  testMatch: "onboarding.spec.ts",
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 240_000,
  reporter: [["./tests-compose/onboarding-reporter.ts"]],
  use: { trace: "off", screenshot: "off", video: "off" },
  projects: [
    { name: "chromium", grep: /desktop first boot/, use: { ...devices["Desktop Chrome"] } },
    { name: "mobile", dependencies: ["chromium"], grep: /mobile setup/, use: { ...devices["Pixel 7"] } },
  ],
});
