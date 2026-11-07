// Runs in the light and dark projects, so every screen is checked in both themes.
import type { Page } from "@playwright/test";
import { hrefFor, routes } from "../src/routes.ts";
import { expect, expectAccessible, settled, test } from "./fixtures.ts";

const check = (page: Page, what: string, theme: string) => expectAccessible(page, `${what} (${theme})`);

// States that appear only after interaction, each in its own test.
test.describe("after interaction", () => {
  test("search results and an empty search pass axe", async ({ page }, info) => {
    await page.goto("/#/overview");
    await settled(page);
    await page.getByRole("searchbox", { name: "Search resources" }).fill("orders");
    await expect(page.getByRole("region", { name: "Search results" })).toBeVisible();
    await check(page, "search results", info.project.name);
    await page.getByRole("searchbox", { name: "Search resources" }).fill("zzz");
    await expect(page.getByText(/Nothing matches/)).toBeVisible();
    await check(page, "empty search", info.project.name);
  });

  test("a delete confirmation, a notice and an empty list pass axe", async ({ page }, info) => {
    await page.goto("/#/s3");
    await settled(page);
    await page.getByRole("button", { name: /^reports\/summary\.html/ }).click();
    await page.getByRole("region", { name: "File details" }).getByRole("button", { name: "Delete file" }).click();
    await check(page, "delete confirmation", info.project.name);
    await page.getByRole("button", { name: "Cancel" }).click();
    await page.getByRole("button", { name: "Download" }).click();
    await expect(page.getByText(/nothing was downloaded/)).toBeVisible();
    await page.getByRole("searchbox", { name: "Filter by name" }).fill("zzz");
    await expect(page.getByText(/No files match/)).toBeVisible();
    await check(page, "notice and empty list", info.project.name);
  });

  test("the item form passes axe", async ({ page }, info) => {
    await page.goto("/#/dynamodb");
    await settled(page);
    await page.getByRole("button", { name: "Add item" }).click();
    await check(page, "new item form", info.project.name);
  });

  test("a restore confirmation passes axe", async ({ page }, info) => {
    await page.goto("/#/snapshots");
    await settled(page);
    await page.getByRole("button", { name: "Restore seed-data" }).click();
    await check(page, "restore confirmation", info.project.name);
  });

  test("a purged queue passes axe", async ({ page }, info) => {
    await page.goto("/#/sqs");
    await settled(page);
    await page.getByRole("textbox", { name: "Type the queue name to confirm" }).fill("orders-dlq");
    await page.getByRole("button", { name: "Purge messages" }).click();
    await expect(page.getByText(/Purged orders-dlq/)).toBeVisible();
    await check(page, "after purge", info.project.name);
  });
});

for (const route of routes) {
  test.describe(route.label, () => {
    test("loads under the CSP, labels example data and passes axe", async ({ page }, info) => {
      await page.goto(`/${hrefFor(route.id)}`);
      await expect(page.getByRole("heading", { level: 1, name: route.label })).toBeVisible();
      await settled(page);
      await expect(page.locator("main").getByText("Example data").first()).toBeVisible();
      const scheme = await page.evaluate(() => getComputedStyle(document.documentElement).colorScheme);
      expect(scheme).toBe(info.project.name);
      await expectAccessible(page, `${route.label} (${info.project.name})`);
    });

    test("fits a phone screen and passes axe there", async ({ page }, info) => {
      await page.setViewportSize({ width: 390, height: 844 });
      await page.goto(`/${hrefFor(route.id)}`);
      await settled(page);
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
      expect(overflow, "horizontal page scroll").toBe(0);
      const nav = await page.getByRole("navigation", { name: "Main" }).boundingBox();
      const main = await page.getByRole("main").boundingBox();
      expect(nav!.y + nav!.height, "the sidebar stacks above the content").toBeLessThanOrEqual(main!.y);
      await expectAccessible(page, `${route.label} at phone width (${info.project.name})`);
    });
  });
}
