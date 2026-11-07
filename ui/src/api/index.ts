import { createAdminStatusApi } from "./admin.ts";
import { hostileSeed } from "./hostileData.ts";
import { createMockApi } from "./mock.ts";
import { exampleSeed } from "./mockData.ts";
import type { DashboardApi } from "./types.ts";

/**
 * Chooses the API for this build. Resources always come from the mock, because the server
 * has no endpoints for them yet. With VITE_NEXUS_API=live, server status comes from the
 * real admin API.
 *
 * The hostile build mode seeds script payloads for the security tests. Vite replaces
 * import.meta.env.MODE with a constant, so a production build drops that data entirely.
 */
export function createApi(): DashboardApi {
  const now = new Date();
  const mock = createMockApi(import.meta.env.MODE === "hostile" ? hostileSeed(now) : exampleSeed(now));
  if (import.meta.env.VITE_NEXUS_API !== "live") return mock;
  return { ...mock, status: createAdminStatusApi((input, init) => fetch(input, init)) };
}
