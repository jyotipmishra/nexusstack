import { useCallback, useEffect, useState } from "react";

export type Theme = "light" | "dark";

// The theme choice is the only thing the dashboard stores in the browser.
export const themeStorageKey = "nexus-theme";
const darkQuery = "(prefers-color-scheme: dark)";

/** The user's saved choice, or null if they haven't chosen or storage is unavailable. */
export function storedTheme(): Theme | null {
  try {
    const value = localStorage.getItem(themeStorageKey);
    return value === "light" || value === "dark" ? value : null;
  } catch {
    return null;
  }
}

/**
 * Marks the page with the user's choice. Without a choice the stylesheet follows the
 * operating system through prefers-color-scheme.
 */
export function applyTheme(theme: Theme | null): void {
  if (theme) document.documentElement.dataset.theme = theme;
  else delete document.documentElement.dataset.theme;
}

export function useTheme(): { theme: Theme; choose: (theme: Theme) => void } {
  const [chosen, setChosen] = useState(storedTheme);
  const [systemDark, setSystemDark] = useState(() => matchMedia(darkQuery).matches);

  useEffect(() => {
    const media = matchMedia(darkQuery);
    const onChange = (event: MediaQueryListEvent) => setSystemDark(event.matches);
    media.addEventListener("change", onChange);
    return () => media.removeEventListener("change", onChange);
  }, []);

  useEffect(() => applyTheme(chosen), [chosen]);

  const choose = useCallback((theme: Theme) => {
    setChosen(theme);
    try {
      localStorage.setItem(themeStorageKey, theme);
    } catch {
      // Storage can be disabled. The choice still holds until the page is closed.
    }
  }, []);

  return { theme: chosen ?? (systemDark ? "dark" : "light"), choose };
}
