// jsdom has no matchMedia. This stands in for the operating system's dark mode setting.
type Listener = (event: MediaQueryListEvent) => void;

let dark = false;
const listeners = new Set<Listener>();

export function installMatchMedia(prefersDark: boolean): void {
  dark = prefersDark;
  listeners.clear();
  window.matchMedia = (query: string) =>
    ({
      get matches() {
        return query === "(prefers-color-scheme: dark)" && dark;
      },
      media: query,
      addEventListener: (_: string, l: Listener) => listeners.add(l),
      removeEventListener: (_: string, l: Listener) => listeners.delete(l),
    }) as unknown as MediaQueryList;
}

/** Changes the OS setting and notifies the page, as the browser does. */
export function setSystemDark(prefersDark: boolean): void {
  dark = prefersDark;
  for (const l of listeners) l({ matches: prefersDark } as MediaQueryListEvent);
}

export function listenerCount(): number {
  return listeners.size;
}
