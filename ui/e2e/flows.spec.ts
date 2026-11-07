// User journeys through the production build, including keyboard use.
import { expect, settled, test } from "./fixtures.ts";

test("everything is reachable by keyboard, with a visible focus ring", async ({ page }) => {
  await page.goto("/");
  await settled(page);
  await page.keyboard.press("Tab");
  const skip = page.getByRole("button", { name: "Skip to content" });
  await expect(skip).toBeFocused();
  await expect(skip).toBeVisible();

  await page.keyboard.press("Tab");
  const overview = page.getByRole("link", { name: "Overview" });
  await expect(overview).toBeFocused();
  const outline = await overview.evaluate((el) => {
    const s = getComputedStyle(el);
    return { style: s.outlineStyle, width: s.outlineWidth };
  });
  expect(outline).toEqual({ style: "solid", width: "2px" });

  for (let i = 0; i < 6; i++) await page.keyboard.press("Tab");
  await expect(page.getByRole("link", { name: /^Logs/ })).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("heading", { level: 1, name: "Logs" })).toBeFocused();

  // Chips move with the arrow keys, as radio groups do.
  await page.getByRole("radio", { name: "All" }).first().focus();
  await page.keyboard.press("ArrowRight");
  await expect(page.getByRole("radio", { name: "Info" })).toBeFocused();
  await page.keyboard.press("Space");
  await expect(page.getByRole("radio", { name: "Info" })).toHaveAttribute("aria-checked", "true");
});

test("skip to content moves focus past the navigation", async ({ page }) => {
  await page.goto("/");
  await page.keyboard.press("Tab");
  await page.keyboard.press("Enter");
  await expect(page.getByRole("main")).toBeFocused();
});

test("search jumps to a resource", async ({ page }) => {
  await page.goto("/");
  await page.getByRole("searchbox", { name: "Search resources" }).fill("assets");
  await page.getByRole("link", { name: /assets-local/ }).click();
  await expect(page).toHaveURL(/#\/s3\/assets-local$/);
  await expect(page.getByRole("radio", { name: "assets-local" })).toHaveAttribute("aria-checked", "true");
  await page.goBack();
  await expect(page.getByRole("heading", { level: 1, name: "Overview" })).toBeVisible();
});

test("purging a queue needs its name, and the change is logged", async ({ page }) => {
  await page.goto("/#/overview");
  await expect(page.getByText("orders-dlq has 4 failed messages.")).toBeVisible();
  await page.getByRole("button", { name: "Inspect queue" }).click();
  const purge = page.getByRole("button", { name: "Purge messages" });
  await expect(purge).toBeDisabled();
  await page.getByRole("textbox", { name: "Type the queue name to confirm" }).fill("orders-dlq");
  await purge.click();
  await expect(page.getByText("Purged orders-dlq, deleting 4 messages.")).toBeVisible();
  await expect(page.getByText(/nothing to purge/)).toBeVisible();

  await page.getByRole("link", { name: /^Overview/ }).click();
  await expect(page.getByText("orders-dlq has 4 failed messages.")).toHaveCount(0);
  await page.getByRole("link", { name: /^Security/ }).click();
  await expect(page.getByRole("table", { name: "Activity log" }).getByRole("row").nth(1)).toContainText("Purged orders-dlq");
});

test("files can be uploaded, inspected and deleted", async ({ page }) => {
  await page.goto("/#/s3");
  await page.getByRole("button", { name: "Upload file" }).click();
  await expect(page.getByText("Added uploads/example-1.csv to invoices-dev. This is example data.")).toBeVisible();
  const details = page.getByRole("region", { name: "File details" });
  await expect(details.getByText("uploads/example-1.csv", { exact: true })).toBeVisible();
  await details.getByRole("button", { name: "Delete file" }).click();
  await expect(details).toContainText("permanently removes it from invoices-dev");
  await details.getByRole("button", { name: "Delete file" }).click();
  await expect(page.getByText("Deleted uploads/example-1.csv.")).toBeVisible();
  await expect(page.getByRole("button", { name: /^uploads\/example-1\.csv/ })).toHaveCount(0);
});

test("items can be queried, added and edited", async ({ page }) => {
  await page.goto("/#/dynamodb");
  await page.getByRole("textbox", { name: "Query by customerId" }).fill("cust-1001");
  await page.getByRole("button", { name: "Run query" }).click();
  await expect(page.getByText(/^2 items ·/)).toBeVisible();
  await page.getByRole("button", { name: "Show all" }).click();

  await page.getByRole("button", { name: "Add item" }).click();
  const form = page.getByRole("region", { name: "New item" });
  await form.getByRole("textbox", { name: "customerId (key)" }).fill("cust-3000");
  await form.getByRole("textbox", { name: "orderId (key)" }).fill("o-3000");
  await form.getByRole("button", { name: "Add item" }).click();
  await expect(page.getByText("Added item cust-3000 / o-3000 to orders.")).toBeVisible();

  await page.getByRole("button", { name: /^cust-3000/ }).click();
  const edit = page.getByRole("region", { name: "Edit item" });
  await edit.getByRole("textbox", { name: "status" }).fill("paid");
  await edit.getByRole("button", { name: "Save changes" }).click();
  await expect(page.getByText("Saved item cust-3000 / o-3000.")).toBeVisible();
  await expect(page.getByRole("button", { name: /^cust-3000/ })).toContainText("paid");
});

test("restoring a snapshot needs its name", async ({ page }) => {
  await page.goto("/#/snapshots");
  await page.getByRole("button", { name: "Restore before-migration" }).click();
  const restore = page.getByRole("button", { name: "Restore and replace" });
  await expect(restore).toBeDisabled();
  await page.getByRole("textbox", { name: "Type the snapshot name to confirm" }).fill("before-migration");
  await restore.click();
  await expect(page.getByText("Restored before-migration. This is example data, so nothing changed.")).toBeVisible();
});
