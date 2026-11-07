import { act, renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { installMatchMedia, listenerCount, setSystemDark } from "../test/media.ts";
import { storedTheme, themeStorageKey, useTheme } from "./theme.ts";

describe("theme", () => {
  it("follows the operating system until the user chooses", () => {
    installMatchMedia(true);
    const { result } = renderHook(() => useTheme());
    expect(result.current.theme).toBe("dark");
    expect(document.documentElement.dataset.theme).toBeUndefined();

    act(() => setSystemDark(false));
    expect(result.current.theme).toBe("light");
  });

  it("remembers the user's choice and stops following the system", () => {
    const { result, unmount } = renderHook(() => useTheme());
    act(() => result.current.choose("dark"));
    expect(result.current.theme).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(localStorage.getItem(themeStorageKey)).toBe("dark");

    act(() => setSystemDark(false));
    expect(result.current.theme).toBe("dark");
    unmount();
    expect(listenerCount()).toBe(0);

    expect(renderHook(() => useTheme()).result.current.theme).toBe("dark");
  });

  it("ignores a stored value that isn't a theme", () => {
    localStorage.setItem(themeStorageKey, "<script>");
    expect(storedTheme()).toBeNull();
  });

  it("still works when the browser blocks storage", () => {
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    const { result } = renderHook(() => useTheme());
    expect(result.current.theme).toBe("light");
    act(() => result.current.choose("dark"));
    expect(result.current.theme).toBe("dark");
  });
});
