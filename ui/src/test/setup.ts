import "@testing-library/jest-dom/vitest";
import { cleanup } from "@testing-library/react";
import { afterEach, beforeEach } from "vitest";
import { installMatchMedia } from "./media.ts";

// Tests marked @vitest-environment node, such as the lint checks, have no DOM to reset.
const browser = typeof window !== "undefined";

beforeEach(() => {
  if (!browser) return;
  installMatchMedia(false);
  history.replaceState(null, "", "/");
});

afterEach(() => {
  if (!browser) return;
  cleanup();
  localStorage.clear();
  delete document.documentElement.dataset.theme;
});
