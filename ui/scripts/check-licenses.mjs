// Fails if any installed package has a license outside the allowed lists. It reads the
// committed lockfile, so it checks exactly what `npm ci` installs.
import { readFileSync } from "node:fs";

const lock = /** @type {{ packages: Record<string, { version: string; license?: string; dev?: boolean }> }} */ (
  JSON.parse(readFileSync(new URL("../package-lock.json", import.meta.url), "utf8"))
);

// Permissive licenses, allowed anywhere.
const permissive = new Set(["MIT", "MIT-0", "ISC", "BSD-2-Clause", "BSD-3-Clause", "Apache-2.0", "0BSD", "BlueOak-1.0.0", "CC0-1.0"]);

// Allowed only for these packages, with the reason.
/** @type {Record<string, { packages: (string | RegExp)[]; shipped: boolean }>} */
const exceptions = {
  // Fonts bundled into the dashboard. The SIL Open Font License allows bundling and
  // redistribution with software, as long as the fonts aren't sold on their own.
  "OFL-1.1": { packages: ["@fontsource/ibm-plex-sans", "@fontsource/ibm-plex-mono"], shipped: true },
  // Build and test tools, used unmodified and never shipped in the dashboard.
  "MPL-2.0": { packages: ["axe-core", "@axe-core/playwright", "lightningcss", /^lightningcss-/], shipped: false },
  // Browser support data read by the CSS build. Nothing from it is shipped.
  "CC-BY-4.0": { packages: ["caniuse-lite"], shipped: false },
};

const problems = [];
for (const [path, meta] of Object.entries(lock.packages)) {
  if (!path) continue;
  const name = path.slice(path.lastIndexOf("node_modules/") + "node_modules/".length);
  const license = meta.license;
  if (license !== undefined && permissive.has(license)) continue;
  const exception = license === undefined ? undefined : exceptions[license];
  const listed = exception?.packages.some((p) => (typeof p === "string" ? p === name : p.test(name)));
  if (!exception || !listed) {
    problems.push(`${name}@${meta.version}: ${license ?? "no license field"}`);
  } else if (!exception.shipped && !meta.dev) {
    problems.push(`${name}@${meta.version}: ${license} is allowed only as a development dependency`);
  }
}

if (problems.length > 0) {
  console.error(`Licenses that need review:\n  ${problems.join("\n  ")}`);
  process.exit(1);
}
console.log(`Checked ${Object.keys(lock.packages).length - 1} packages: all licenses are allowed.`);
