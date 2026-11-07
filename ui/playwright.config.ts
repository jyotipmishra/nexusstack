import { defineConfig, devices } from "@playwright/test";

// Every server is the production build behind `vite preview`, which sends the CSP and other
// headers from security-headers.ts. `npm run e2e` builds all three variants first.
export const ports = { example: 4173, hostile: 4174, live: 4175, liveNoToken: 4176, nexusData: 4850, nexusAdmin: 4851 };
const dataDir = ".e2e-nexus";
const adminUrl = `http://127.0.0.1:${ports.nexusAdmin}`;
const preview = (outDir: string, port: number) => `npx vite preview --outDir ${outDir} --port ${port} --strictPort`;
const base = (port: number) => `http://127.0.0.1:${port}`;
const chromium = devices["Desktop Chrome"];

export default defineConfig({
  testDir: "e2e",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0, // A flaky test is a bug to fix, not to retry. See docs/TESTING.md.
  reporter: process.env.CI ? [["list"], ["html", { open: "never" }]] : "list",
  use: { trace: "retain-on-failure" },
  projects: [
    { name: "light", testMatch: /(screens|flows)\.spec\.ts/, use: { ...chromium, baseURL: base(ports.example), colorScheme: "light" } },
    { name: "dark", testMatch: /screens\.spec\.ts/, use: { ...chromium, baseURL: base(ports.example), colorScheme: "dark" } },
    {
      name: "theme",
      testMatch: /theme\.spec\.ts/,
      use: { ...chromium, baseURL: base(ports.example), contextOptions: { reducedMotion: "reduce" } },
    },
    { name: "security", testMatch: /security\.spec\.ts/, use: { ...chromium, baseURL: base(ports.hostile) } },
    { name: "live", testMatch: /live\.spec\.ts/, use: { ...chromium, baseURL: base(ports.live) } },
  ],
  webServer: [
    { command: preview("dist", ports.example), url: base(ports.example), reuseExistingServer: !process.env.CI },
    { command: preview("dist-hostile", ports.hostile), url: base(ports.hostile), reuseExistingServer: !process.env.CI },
    {
      // A real NexusStack instance, built from this repository.
      command: `rm -rf ${dataDir} && cd .. && go run ./cmd/nexus up`,
      url: `${adminUrl}/health`,
      env: {
        NEXUS_DATA_DIR: `${process.cwd()}/${dataDir}`,
        NEXUS_DATA_PORT: String(ports.nexusData),
        NEXUS_ADMIN_PORT: String(ports.nexusAdmin),
      },
      timeout: 180_000,
      reuseExistingServer: false,
    },
    {
      command: preview("dist-live", ports.live),
      url: base(ports.live),
      env: { NEXUS_ADMIN_URL: adminUrl, NEXUS_ADMIN_TOKEN_FILE: `${process.cwd()}/${dataDir}/admin-token` },
      reuseExistingServer: false,
    },
    {
      command: preview("dist-live", ports.liveNoToken),
      url: base(ports.liveNoToken),
      env: { NEXUS_ADMIN_URL: adminUrl, NEXUS_ADMIN_TOKEN: "", NEXUS_ADMIN_TOKEN_FILE: "" },
      reuseExistingServer: false,
    },
  ],
});
