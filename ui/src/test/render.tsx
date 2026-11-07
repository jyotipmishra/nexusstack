import { QueryClient } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App } from "../App.tsx";
import { createMockApi } from "../api/mock.ts";
import { exampleSeed, type MockState } from "../api/mockData.ts";
import type { DashboardApi } from "../api/types.ts";

export const now = new Date();

export function exampleApi(change?: (seed: MockState) => void): DashboardApi {
  const seed = exampleSeed(now);
  change?.(seed);
  return createMockApi(seed);
}

/** Renders the whole dashboard at a URL hash, such as "#/s3". */
export function renderApp(hash = "#/", api: DashboardApi = exampleApi()) {
  history.replaceState(null, "", `/${hash}`);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const user = userEvent.setup();
  const view = render(<App api={api} client={client} />);
  return { user, api, client, ...view };
}

/** Rows of the table or list with this accessible name, excluding its header. */
export function rowsOf(name: string): HTMLElement[] {
  const table = screen.queryByRole("table", { name });
  if (table) return within(table).getAllByRole("row").slice(1);
  return within(screen.getByRole("list", { name })).queryAllByRole("button");
}

/** A promise that never settles, for loading states. */
export function never<T>(): Promise<T> {
  return new Promise<T>(() => undefined);
}
