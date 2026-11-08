// Runs the live build against a real NexusStack instance started from this repository.
// The preview server forwards admin API calls, adding the token for /api/ itself, so the
// browser never sees it. A second preview server has no token, as a browser would today.
import { readdirSync, readFileSync } from "node:fs";
import type { Page } from "@playwright/test";
import { ports } from "../playwright.config.ts";
import { hrefFor, routes } from "../src/routes.ts";
import { expect, expectAccessible, settled, test } from "./fixtures.ts";

// A live build must never show example data. These values exist only in the example data.
const exampleValues = [
  "Example data",
  "6,523",
  "7 of 9",
  "orders-dlq has 4",
  "2.4 GB",
  "orders-dlq",
  "notifications",
  "invoices-dev",
  "assets-local",
  "cust-1001",
  "create-order",
  "POST /orders",
  "before-migration",
  "us-east-1",
  "000000000000",
  "Local admin",
];

async function expectNoExampleData(page: Page) {
  const text = await page.locator("body").innerText();
  for (const value of exampleValues) expect(text, `shows "${value}"`).not.toContain(value);
}

for (const colorScheme of ["light", "dark"] as const) {
  for (const width of [1280, 390]) {
    test.describe(`${colorScheme} theme at ${width}px`, () => {
      test.use({ colorScheme, viewport: { width, height: 900 } });

      for (const route of routes) {
        test(`${route.label} shows no example data and passes axe`, async ({ page }) => {
          await page.goto(`/${hrefFor(route.id)}`);
          await expect(page.getByRole("heading", { level: 1, name: route.label })).toBeVisible();
          await settled(page);
          // The instance runs SQS, DynamoDB, S3, STS and IAM, so only the Lambda screen says it isn't built.
          const notBuilt = route.service !== undefined && !["sqs", "dynamodb", "s3"].includes(route.service);
          await expect(page.getByText(notBuilt ? "Not built yet." : "Not available yet.", { exact: true }).first()).toBeVisible();
          await expect(page.getByText("Region and account not available yet")).toBeVisible();
          if (route.id === "overview") await expect(page.getByRole("region", { name: "Server" }).getByText("Responding")).toBeVisible();
          await expectNoExampleData(page);
          await expectAccessible(page, `live ${route.label}, ${colorScheme}, ${width}px`);
        });
      }

      test("search shows no example resources and passes axe", async ({ page }) => {
        await page.goto("/");
        await page.getByRole("searchbox", { name: "Search resources" }).fill("orders");
        const results = page.getByRole("region", { name: "Search results" });
        await expect(results.getByText(/doesn't provide a list of resources to search/)).toBeVisible();
        await expectNoExampleData(page);
        await expectAccessible(page, `live search, ${colorScheme}, ${width}px`);
      });
    });
  }
}

test("the live bundle contains no example data", () => {
  const files = readdirSync("dist-live/assets").filter((f) => f.endsWith(".js"));
  for (const f of files) {
    const js = readFileSync(`dist-live/assets/${f}`, "utf8");
    for (const value of ["orders-dlq", "invoices-dev", "000000000000", "before-migration"]) expect(js).not.toContain(value);
  }
});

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
  await expect(page.getByText(/Live build\. Server status comes from the admin API/)).toBeVisible();

  const table = page.getByRole("table", { name: "API coverage by service" });
  for (const service of real.services) {
    // Matched by the exact name, because "dynamodb" is also part of "dynamodbstreams".
    const row = table.getByRole("row").filter({ has: page.getByRole("cell", { name: service.name, exact: true }) });
    const counts = ["full", "partial", "stub", "none"].map((l) => String(service.operations[l] ?? 0));
    await expect(row.getByRole("cell")).toHaveText([service.name, "Running", ...counts]);
  }
  // Every service the dashboard has a screen for, but the instance doesn't run, is marked as not built.
  const nav = page.getByRole("navigation", { name: "Main" });
  for (const route of routes.filter((r) => r.service !== undefined && !real.services.some((s) => s.name === r.service))) {
    await expect(table.getByRole("row").filter({ has: page.getByRole("cell", { name: route.service!, exact: true }) })).toContainText(
      "Not built yet",
    );
    // Chromium separates the label and the hidden text with a space, as screen readers do.
    await expect(nav.getByRole("link", { name: new RegExp(`^${route.label} ?, not built yet$`) })).toBeVisible();
  }
  await expect(nav.getByRole("link", { name: "SQS", exact: true })).toBeVisible();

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
