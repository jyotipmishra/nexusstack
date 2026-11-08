import { createAdminStatusApi } from "./admin.ts";
import { hostileSeed } from "./hostileData.ts";
import { createMockApi } from "./mock.ts";
import { exampleSeed } from "./mockData.ts";
import type { DashboardApi } from "./types.ts";
import { createUnavailableResources } from "./unavailable.ts";

/**
 * Chooses the API for this build.
 *
 * With VITE_NEXUS_API=live, server status comes from the real admin API, and everything the
 * server doesn't provide yet is unavailable. A live build never shows example data.
 * Otherwise, for design work, everything is example data from the mock.
 *
 * Vite replaces import.meta.env values with constants, so each build keeps only its own
 * branch: a live build has no example data, and a production build has no hostile data.
 */
export function createApi(): DashboardApi {
  if (import.meta.env.VITE_NEXUS_API === "live") {
    return { status: createAdminStatusApi((input, init) => fetch(input, init)), resources: createUnavailableResources() };
  }
  const now = new Date();
  return createMockApi(import.meta.env.MODE === "hostile" ? hostileSeed(now) : exampleSeed(now));
}
