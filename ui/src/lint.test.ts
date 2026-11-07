// @vitest-environment node
// The rendering rules in docs/DASHBOARD.md are enforced by lint, so these check that the
// lint configuration really rejects each banned pattern.
import { fileURLToPath } from "node:url";
import { ESLint } from "eslint";
import { beforeAll, describe, expect, it } from "vitest";

const eslint = new ESLint({ cwd: fileURLToPath(new URL("..", import.meta.url)) });

async function errors(code: string): Promise<string[]> {
  const [result] = await eslint.lintText(code, { filePath: "src/components/StoredLink.tsx" });
  return result!.messages.map((m) => m.message);
}

describe("lint rules", () => {
  // The first run loads the TypeScript project, which takes a few seconds.
  beforeAll(() => errors(""), 60_000);

  it.each([
    [
      "dangerouslySetInnerHTML",
      `export const A = (p: { s: string }) => <div dangerouslySetInnerHTML={{ __html: p.s }} />;`,
      /dangerouslySetInnerHTML is banned/,
    ],
    ["innerHTML", `export function f(e: HTMLElement, s: string) { e.innerHTML = s; }`, /innerHTML and outerHTML are banned/],
    ["innerHTML by index", `export function f(e: HTMLElement, s: string) { e["innerHTML"] = s; }`, /innerHTML and outerHTML are banned/],
    ["outerHTML", `export function f(e: HTMLElement, s: string) { e.outerHTML = s; }`, /innerHTML and outerHTML are banned/],
    [
      "insertAdjacentHTML",
      `export function f(e: HTMLElement, s: string) { e.insertAdjacentHTML("beforeend", s); }`,
      /Parsing strings as HTML/,
    ],
    ["document.write", `export function f(s: string) { document.write(s); }`, /document.write is banned/],
    ["eval", `export function f(s: string): unknown { return eval(s); }`, /eval. can be harmful/],
    ["new Function", `export function f(s: string): unknown { return new Function(s); }`, /eval/],
    ["string timers", `export function f(s: string) { setTimeout(s, 1); }`, /Implied eval/],
    ["javascript: URLs", `export const A = () => <a href="javascript:void 0">x</a>;`, /Script URL/],
    ["srcDoc", `export const A = (p: { s: string }) => <iframe title="x" srcDoc={p.s} />;`, /srcdoc/],
    ["inline styles", `export const A = () => <div style={{ color: "red" }} />;`, /Inline styles break the style-src CSP/],
    ["hard-coded colors", `export const A = () => <div className="bg-[#ff0000]" />;`, /design tokens/],
  ])("rejects %s", async (_name, code, message) => {
    expect(await errors(code)).toEqual(expect.arrayContaining([expect.stringMatching(message)]));
  });

  it("accepts text rendered through React", async () => {
    expect(await errors(`export const A = (p: { s: string }) => <pre className="text-fg">{p.s}</pre>;`)).toEqual([]);
  });
});
