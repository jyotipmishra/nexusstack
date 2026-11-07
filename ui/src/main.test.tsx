import { screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { themeStorageKey } from "./lib/theme.ts";

afterEach(() => {
  document.body.replaceChildren();
  vi.resetModules();
});

describe("startup", () => {
  it("applies the saved theme and renders the dashboard into #root", async () => {
    localStorage.setItem(themeStorageKey, "dark");
    const root = document.createElement("div");
    root.id = "root";
    document.body.append(root);

    await import("./main.tsx");

    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(await screen.findByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
  });

  it("fails clearly if the page has no #root", async () => {
    await expect(import("./main.tsx")).rejects.toThrow("The page has no #root element.");
  });
});
