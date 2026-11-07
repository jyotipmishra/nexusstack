// @vitest-environment node
// Checks the design tokens: text pairs meet WCAG AA (4.5:1), borders and focus rings meet
// 3:1, the two dark blocks agree, and the token table in docs/DASHBOARD.md matches the CSS.
// The end-to-end axe run checks contrast again on the rendered pages.
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

const css = readFileSync(new URL("./styles/tokens.css", import.meta.url), "utf8");
const spec = readFileSync(new URL("../../docs/DASHBOARD.md", import.meta.url), "utf8");

type Tokens = Record<string, string>;

function block(selector: string): Tokens {
  const start = css.indexOf(`${selector} {`);
  expect(start, `tokens.css has a ${selector} block`).toBeGreaterThanOrEqual(0);
  const body = css.slice(start, css.indexOf("}", start));
  return Object.fromEntries([...body.matchAll(/(--[a-z-]+):\s*(#[0-9a-f]{6})/g)].map((m) => [m[1]!, m[2]!]));
}

const light = block(":root");
const dark = block(':root[data-theme="dark"]');
const systemDark = block(':root:not([data-theme="light"])');

function luminance(hex: string): number {
  const [r, g, b] = [1, 3, 5].map((i) => {
    const c = parseInt(hex.slice(i, i + 2), 16) / 255;
    return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r! + 0.7152 * g! + 0.0722 * b!;
}

function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (hi! + 0.05) / (lo! + 0.05);
}

// [foreground, background] pairs the components actually use.
const textPairs: [string, string][] = [
  ["--fg", "--bg"],
  ["--fg", "--panel"],
  ["--fg", "--raised"],
  ["--fg", "--accent-soft"],
  ["--fg", "--warn-soft"],
  ["--fg", "--crit-soft"],
  ["--muted", "--bg"],
  ["--muted", "--panel"],
  ["--muted", "--raised"],
  ["--muted", "--accent-soft"],
  ["--accent-fg", "--panel"],
  ["--accent-fg", "--accent-soft"],
  ["--on-accent", "--accent"],
  ["--good", "--good-soft"],
  ["--warn", "--warn-soft"],
  ["--crit", "--crit-soft"],
  ["--crit", "--panel"],
];

const shapePairs: [string, string][] = [
  ["--line-strong", "--bg"],
  ["--line-strong", "--panel"],
  ["--accent", "--bg"],
  ["--accent", "--panel"],
  ["--accent", "--accent-soft"],
];

describe.each([
  ["light", light],
  ["dark", dark],
])("%s theme", (_name, tokens) => {
  it.each(textPairs)("%s on %s is readable text (4.5:1)", (fg, bg) => {
    expect(contrast(tokens[fg]!, tokens[bg]!)).toBeGreaterThanOrEqual(4.5);
  });

  it.each(shapePairs)("%s on %s is a visible control edge (3:1)", (fg, bg) => {
    expect(contrast(tokens[fg]!, tokens[bg]!)).toBeGreaterThanOrEqual(3);
  });
});

describe("tokens", () => {
  it("define the same names in every theme", () => {
    expect(Object.keys(dark)).toEqual(Object.keys(light));
    expect(systemDark).toEqual(dark);
  });

  it("match the table in docs/DASHBOARD.md", () => {
    const rows = [...spec.matchAll(/^\| `(--[a-z-]+)` \| `(#[0-9a-f]{6})` \| `(#[0-9a-f]{6})` \|/gm)];
    const documented = Object.fromEntries(rows.map((m) => [m[1]!, { light: m[2]!, dark: m[3]! }]));
    const actual = Object.fromEntries(Object.keys(light).map((k) => [k, { light: light[k]!, dark: dark[k]! }]));
    expect(documented).toEqual(actual);
  });
});
