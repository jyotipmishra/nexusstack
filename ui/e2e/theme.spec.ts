import { expect, test } from "./fixtures.ts";

const background = (page: import("@playwright/test").Page) => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
const lightBg = "rgb(246, 249, 252)";
const darkBg = "rgb(18, 26, 23)";

test("follows the operating system until the user chooses", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "dark" });
  await page.goto("/");
  await expect(page.getByRole("radio", { name: "Dark" })).toHaveAttribute("aria-checked", "true");
  await expect.poll(() => background(page)).toBe(darkBg);

  await page.emulateMedia({ colorScheme: "light" });
  await expect(page.getByRole("radio", { name: "Light" })).toHaveAttribute("aria-checked", "true");
  await expect.poll(() => background(page)).toBe(lightBg);
});

test("remembers the user's choice over the system setting", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "light" });
  await page.goto("/");
  await page.getByRole("radio", { name: "Dark" }).click();
  await expect.poll(() => background(page)).toBe(darkBg);

  await page.reload();
  await expect(page.getByRole("radio", { name: "Dark" })).toHaveAttribute("aria-checked", "true");
  await expect.poll(() => background(page)).toBe(darkBg);
  await page.emulateMedia({ colorScheme: "light" });
  await expect.poll(() => background(page)).toBe(darkBg);

  await page.getByRole("radio", { name: "Light" }).click();
  await page.emulateMedia({ colorScheme: "dark" });
  await expect.poll(() => background(page)).toBe(lightBg);
});

test("stores only the theme in the browser", async ({ page, context }) => {
  await page.goto("/#/sqs");
  await page.getByRole("radio", { name: "Dark" }).click();
  await page.getByRole("textbox", { name: "Type the queue name to confirm" }).fill("orders-dlq");
  await page.getByRole("button", { name: "Purge messages" }).click();
  await expect(page.getByText(/Purged orders-dlq/)).toBeVisible();

  const storage = await page.evaluate(() => ({
    local: Object.fromEntries(Object.entries(localStorage)),
    session: Object.keys(sessionStorage),
  }));
  expect(storage).toEqual({ local: { "nexus-theme": "dark" }, session: [] });
  expect(await context.cookies()).toEqual([]);
});

test("loads the bundled fonts from this server only", async ({ page }) => {
  const fontUrls: string[] = [];
  page.on("request", (r) => {
    if (r.resourceType() === "font") fontUrls.push(r.url());
  });
  await page.goto("/#/s3");
  await expect(page.getByRole("heading", { level: 1, name: "S3" })).toBeVisible();
  await page.evaluate(() => document.fonts.ready);
  expect(await page.evaluate(() => document.fonts.check('14px "IBM Plex Sans"') && document.fonts.check('12px "IBM Plex Mono"'))).toBe(
    true,
  );
  expect(fontUrls.length).toBeGreaterThan(0);
  for (const url of fontUrls) expect(new URL(url).origin).toBe(new URL(page.url()).origin);
});
