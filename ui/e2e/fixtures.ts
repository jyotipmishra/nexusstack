import AxeBuilder from "@axe-core/playwright";
import { expect, test as base, type Page } from "@playwright/test";

export interface Violation {
  directive: string;
  blocked: string;
  sample: string;
}

interface Guard {
  violations: Violation[];
  errors: string[];
}

/**
 * Every test fails on a CSP violation, an uncaught error, a console error, an alert or
 * confirm dialog, or a payload that ran. Tests that provoke violations or errors on
 * purpose read and clear them with takeViolations and takeErrors.
 */
export const test = base.extend<{ guard: Guard; takeViolations: () => Violation[]; takeErrors: () => string[] }>({
  guard: [
    async ({ page }, use) => {
      const violations: Violation[] = [];
      const errors: string[] = [];
      await page.exposeFunction("__reportViolation", (v: Violation) => violations.push(v));
      await page.addInitScript(() => {
        document.addEventListener("securitypolicyviolation", (e) => {
          (window as unknown as { __reportViolation: (v: unknown) => void }).__reportViolation({
            directive: e.effectiveDirective,
            blocked: e.blockedURI,
            sample: e.sample,
          });
        });
      });
      page.on("pageerror", (e) => errors.push(`pageerror: ${e.message}`));
      page.on("console", (m) => {
        if (m.type() === "error") errors.push(`console: ${m.text()}`);
      });
      page.on("dialog", (d) => {
        errors.push(`dialog: ${d.message()}`);
        void d.dismiss();
      });
      await use({ violations, errors });
      expect(violations, "CSP violations").toEqual([]);
      expect(errors, "errors and dialogs").toEqual([]);
      if (!page.isClosed()) expect(await page.evaluate(() => (window as { __nexusXss?: unknown }).__nexusXss)).toBeUndefined();
    },
    { auto: true },
  ],
  takeViolations: async ({ guard }, use) => {
    await use(() => guard.violations.splice(0));
  },
  takeErrors: async ({ guard }, use) => {
    await use(() => guard.errors.splice(0));
  },
});

export { expect };

/** Runs axe with every rule, including contrast, and fails on any violation. */
export async function expectAccessible(page: Page, context: string): Promise<void> {
  const results = await new AxeBuilder({ page }).analyze();
  const summary = results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`);
  expect(summary, `axe violations on ${context}`).toEqual([]);
}

/** Waits until the screen's data has loaded. */
export async function settled(page: Page): Promise<void> {
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
  await expect(page.getByText("Loading…")).toHaveCount(0);
}
