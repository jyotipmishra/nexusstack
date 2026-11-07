// Runs against the hostile build, whose example data holds script payloads in S3 objects,
// queue messages, table items, logs, traces and the activity log. The fixture fails any
// test where a payload runs, a dialog opens or the CSP reports a violation.
import { readdirSync, readFileSync } from "node:fs";
import { payloads } from "../src/api/hostileData.ts";
import { hrefFor, routes } from "../src/routes.ts";
import { contentSecurityPolicy, securityHeaders } from "../security-headers.ts";
import { expect, expectAccessible, settled, test } from "./fixtures.ts";

async function expectInert(page: import("@playwright/test").Page) {
  const found = await page.evaluate(() => {
    const bad: string[] = [];
    for (const el of document.querySelectorAll("body *")) {
      const tag = el.tagName.toLowerCase();
      if (["script", "iframe", "frame", "object", "embed", "img", "image", "foreignobject", "style", "link", "base"].includes(tag))
        bad.push(tag);
      for (const attr of el.getAttributeNames()) if (/^on/i.test(attr)) bad.push(`${tag}[${attr}]`);
    }
    for (const a of document.querySelectorAll("a")) {
      if (!/^(#\/|https?:\/\/)/.test(a.getAttribute("href") ?? "")) bad.push(`a[href=${a.getAttribute("href")}]`);
    }
    return bad;
  });
  expect(found).toEqual([]);
}

test("every response carries the security headers", async ({ page, request }) => {
  const response = await page.goto("/");
  const headers = response!.headers();
  for (const [name, value] of Object.entries(securityHeaders)) expect(headers[name.toLowerCase()]).toBe(value);

  const assets = readdirSync("dist-hostile/assets");
  for (const asset of assets.filter((a) => /\.(js|css|woff2)$/.test(a)).slice(0, 4)) {
    const r = await request.get(`/assets/${asset}`);
    expect(r.headers()["content-security-policy"]).toBe(contentSecurityPolicy);
    expect(r.headers()["x-content-type-options"]).toBe("nosniff");
  }
});

test("the built page has no inline scripts or styles", () => {
  const html = readFileSync("dist-hostile/index.html", "utf8");
  expect(html).not.toMatch(/<script(?![^>]*\bsrc=)[^>]*>/);
  expect(html).not.toMatch(/<style|\sstyle=/);
});

test("the production build contains no hostile test data", () => {
  const js = readdirSync("dist/assets").filter((a) => a.endsWith(".js"));
  for (const file of js) expect(readFileSync(`dist/assets/${file}`, "utf8")).not.toContain("__nexusXss");
});

// A control for the tests above: it proves the policy is active and that the fixture
// notices violations, so "no violations" elsewhere means something.
test("the CSP really blocks scripts and styles injected into the page", async ({ page, takeViolations, takeErrors }) => {
  await page.goto("/");
  await settled(page);

  const outcome = await page.evaluate(() => {
    const attempts: Record<string, () => void> = {
      // eslint-disable-next-line no-restricted-syntax -- A deliberate injection, to prove the CSP blocks it.
      html: () => document.body.insertAdjacentHTML("beforeend", "<img src=x onerror=\"window.__nexusXss='html'\">"),
      script: () => {
        const script = document.createElement("script");
        script.textContent = "window.__nexusXss='script'";
        document.body.append(script);
      },
      handler: () => document.createElement("img").setAttribute("onerror", "window.__nexusXss='handler'"),
    };
    const results: Record<string, string> = {};
    for (const [name, attempt] of Object.entries(attempts)) {
      try {
        attempt();
        results[name] = "allowed";
      } catch (e) {
        results[name] = (e as Error).name;
      }
    }
    const div = document.createElement("div");
    div.setAttribute("style", "color: red");
    document.body.append(div);
    results.style = getComputedStyle(div).color;
    return results;
  });
  expect(outcome).toEqual({ html: "TypeError", script: "TypeError", handler: "TypeError", style: "rgb(27, 42, 61)" });

  const seen: { directive: string; sample: string }[] = [];
  await expect
    .poll(() => {
      seen.push(...takeViolations());
      return seen.map((v) => `${v.directive} ${v.sample.split("|")[0]}`).sort();
    })
    .toEqual([
      "require-trusted-types-for Element insertAdjacentHTML",
      "require-trusted-types-for Element onerror",
      "require-trusted-types-for HTMLScriptElement textContent",
      "style-src-attr ",
    ]);
  expect(await page.evaluate(() => (window as { __nexusXss?: unknown }).__nexusXss)).toBeUndefined();

  // The browser also logs each block.
  const logged: string[] = [];
  await expect
    .poll(() => {
      logged.push(...takeErrors());
      return ["TrustedHTML", "TrustedScript", "inline style"].filter((text) => !logged.some((line) => line.includes(text)));
    })
    .toEqual([]);
});

for (const route of routes) {
  test(`hostile data stays inert on ${route.label}`, async ({ page }) => {
    await page.goto(`/${hrefFor(route.id)}`);
    await settled(page);
    await expectInert(page);
  });
}

test("hostile files show as text with no live preview or unsafe link", async ({ page }) => {
  await page.goto("/#/s3");
  await settled(page);
  await page.getByRole("button", { name: /^attack\/<img/ }).click();
  const details = page.getByRole("region", { name: "File details" });
  await expect(details.getByText(`attack/${payloads.img}.html`)).toBeVisible();
  await expect(details.getByLabel(/^Contents of attack/)).toContainText(payloads.script);
  await expect(details.getByText(payloads.link, { exact: true })).toBeVisible();
  await expect(details.getByRole("link")).toHaveCount(0);

  await page.getByRole("button", { name: /^attack\/image\.svg/ }).click();
  await expect(details.getByLabel(/^Contents of attack\/image\.svg/)).toHaveText(payloads.svg);
  await expect(details.getByText(payloads.dataLink, { exact: true })).toBeVisible();
  await expectInert(page);
  await expectAccessible(page, "hostile S3 file");
});

test("hostile items, messages, logs and activity show as text", async ({ page }) => {
  await page.goto("/#/dynamodb");
  await settled(page);
  await page.getByRole("button", { name: /^<img/ }).click();
  await expect(page.getByRole("textbox", { name: "orderId (key)" })).toHaveValue(payloads.script);
  await expectInert(page);

  await page.goto("/#/sqs/orders-dlq");
  await settled(page);
  await expect(page.getByText(payloads.svg, { exact: true })).toBeVisible();
  await page.getByRole("textbox", { name: "Message body" }).fill(payloads.img);
  await page.getByRole("button", { name: "Send message" }).click();
  await expect(page.getByRole("table", { name: "Messages waiting in orders-dlq" }).getByText(payloads.img, { exact: true })).toBeVisible();
  await expectInert(page);

  await page.goto("/#/logs");
  await settled(page);
  await expect(page.getByText(payloads.script, { exact: true })).toBeVisible();
  await page.getByRole("radio", { name: payloads.img }).click();
  await expectInert(page);

  await page.goto("/#/security");
  await settled(page);
  await expect(page.getByText(payloads.script, { exact: true })).toBeVisible();
  await expectInert(page);
});

test("a hostile name in the address stays text", async ({ page }) => {
  await page.goto(`/${hrefFor("s3", payloads.img)}`);
  await settled(page);
  await page.goto(`/#/${encodeURIComponent(payloads.script)}`);
  await expect(page.getByRole("heading", { level: 1, name: "Overview" })).toBeVisible();
  await expectInert(page);
});
