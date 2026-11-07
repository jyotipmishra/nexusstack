// Runs the live build against a real NexusStack instance started from this repository.
// The preview server forwards admin API calls, adding the token for /api/ itself, so the
// browser never sees it. A second preview server has no token, as a browser would today.
import { readdirSync, readFileSync } from "node:fs";
import { ports } from "../playwright.config.ts";
import { expect, expectAccessible, settled, test } from "./fixtures.ts";

const adminUrl = `http://127.0.0.1:${ports.nexusAdmin}`;
const token = () => readFileSync(".e2e-nexus/admin-token", "utf8").trim();

test("shows the real instance's health, readiness and coverage", async ({ page, request }) => {
  const real = (await (await request.get(`${adminUrl}/api/v1/status`, { headers: { Authorization: `Bearer ${token()}` } })).json()) as {
    services: { name: string; operations: Record<string, number> }[];
  };
  expect(real.services.length).toBeGreaterThan(0);

  const sent: string[] = [];
  page.on("request", (r) => {
    if (r.headers()["authorization"]) sent.push(r.url());
  });

  await page.goto("/");
  await settled(page);
  const server = page.getByRole("region", { name: "Server" });
  await expect(server.getByText("Live from the admin API")).toBeVisible();
  await expect(server.getByText("Responding")).toBeVisible();
  await expect(server.getByText("Ready", { exact: true })).toBeVisible();
  await expect(server.getByText("All healthy")).toBeVisible();
  await expect(page.getByText(/Server status is live from the admin API/)).toBeVisible();

  const table = page.getByRole("table", { name: "API coverage by service" });
  for (const service of real.services) {
    const row = table.getByRole("row").filter({ hasText: service.name });
    const counts = ["full", "partial", "stub", "none"].map((l) => String(service.operations[l] ?? 0));
    await expect(row.getByRole("cell")).toHaveText([service.name, ...counts]);
  }

  expect(sent, "requests from the browser that carried a token").toEqual([]);
  await expectAccessible(page, "live overview");
});

test("never puts the admin token in the bundle", () => {
  const files = readdirSync("dist-live/assets").filter((f) => /\.(js|css|html)$/.test(f));
  for (const f of files) expect(readFileSync(`dist-live/assets/${f}`, "utf8")).not.toContain(token());
});

test("explains that status needs sign-in when the browser has no token", async ({ page, takeErrors }) => {
  await page.goto(`http://127.0.0.1:${ports.liveNoToken}/`);
  await settled(page);
  await expect(page.getByText("Responding")).toBeVisible();
  await expect(page.getByText("Ready", { exact: true })).toBeVisible();
  await expect(page.getByText(/dashboard sign-in isn't built yet/)).toBeVisible();
  await expect(page.getByRole("table", { name: "API coverage by service" })).toHaveCount(0);
  // The browser logs each refused request. Those 401s are expected here, and nothing else is.
  const errors = takeErrors();
  expect(errors.length).toBeGreaterThan(0);
  for (const e of errors) expect(e).toContain("401 (Unauthorized)");
});
