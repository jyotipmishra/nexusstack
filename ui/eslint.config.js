import js from "@eslint/js";
import reactHooks from "eslint-plugin-react-hooks";
import globals from "globals";
import tseslint from "typescript-eslint";

// The dashboard displays untrusted data, so anything that turns a string into markup or
// code is an error. See "Rendering rules" in docs/DASHBOARD.md.
const unsafeRendering = [
  {
    selector: "JSXAttribute[name.name='dangerouslySetInnerHTML'], Property[key.name='dangerouslySetInnerHTML']",
    message: "Stored data must render as text. dangerouslySetInnerHTML is banned.",
  },
  {
    selector: "MemberExpression[property.name=/^(innerHTML|outerHTML)$/], MemberExpression[property.value=/^(innerHTML|outerHTML)$/]",
    message: "innerHTML and outerHTML are banned. Render text through React instead.",
  },
  {
    selector: "CallExpression[callee.property.name=/^(insertAdjacentHTML|createContextualFragment|setHTMLUnsafe|parseHTMLUnsafe)$/]",
    message: "Parsing strings as HTML is banned.",
  },
  {
    selector: "CallExpression[callee.object.name='document'][callee.property.name=/^write(ln)?$/]",
    message: "document.write is banned.",
  },
  {
    selector: "JSXAttribute[name.name=/^(srcDoc|srcdoc)$/]",
    message: "srcdoc renders a string as a live page, which is banned.",
  },
  {
    selector: "JSXAttribute[name.name='style']",
    message: "Inline styles break the style-src CSP. Use Tailwind classes or SVG attributes.",
  },
  {
    selector: "Literal[value=/#[0-9a-fA-F]{3,8}\\b/], TemplateElement[value.raw=/#[0-9a-fA-F]{3,8}\\b/]",
    message: "Colors come from design tokens in src/styles/tokens.css, never hard-coded values.",
  },
];

export default tseslint.config(
  { ignores: ["dist", "dist-hostile", "dist-live", "coverage", "playwright-report", "test-results"] },
  js.configs.recommended,
  ...tseslint.configs.recommendedTypeChecked,
  {
    languageOptions: {
      globals: { ...globals.browser, ...globals.node },
      parserOptions: { projectService: { allowDefaultProject: ["*.js", "scripts/*.mjs"] }, tsconfigRootDir: import.meta.dirname },
    },
    plugins: { "react-hooks": reactHooks },
    rules: {
      ...reactHooks.configs.recommended.rules,
      "@typescript-eslint/require-await": "off",
      "no-eval": "error",
      "no-implied-eval": "off",
      "@typescript-eslint/no-implied-eval": "error",
      "no-new-func": "error",
      "no-script-url": "error",
      "no-restricted-syntax": ["error", ...unsafeRendering],
    },
  },
  {
    // Tests use hostile strings, such as javascript: URLs and colors, but the markup bans still apply.
    files: ["src/**/*.test.{ts,tsx}", "src/test/**", "e2e/**"],
    rules: { "no-restricted-syntax": ["error", ...unsafeRendering.slice(0, -1)], "no-script-url": "off" },
  },
  {
    // Small Node scripts in plain JavaScript, which have no types to check against.
    files: ["**/*.{js,mjs}"],
    ...tseslint.configs.disableTypeChecked,
  },
  {
    // Playwright fixtures call a function named use, which isn't a React hook.
    files: ["e2e/**"],
    rules: { "react-hooks/rules-of-hooks": "off" },
  },
);
