// The real admin API client. Today it covers the only endpoints the server has:
// GET /health, GET /ready and GET /api/v1/status (see admin/admin.go).
//
// It never sends a token. The spec has the server issue an HttpOnly session cookie at
// sign-in, so the browser attaches credentials itself and JavaScript never sees them.
// Until sign-in exists, /api/v1/status answers 401 unless a development proxy adds the
// token (see vite.config.ts).
import { ApiError, type AdminStatus, type CoverageLevel, type Readiness, type ServiceOperations, type StatusApi } from "./types.ts";

const levels: readonly CoverageLevel[] = ["full", "partial", "stub", "none"];

type Fetch = (input: string, init: RequestInit) => Promise<Response>;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isStringArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every((v) => typeof v === "string");
}

function invalid(path: string): ApiError {
  return new ApiError("invalid", `The admin API sent a response to ${path} that this dashboard doesn't understand.`);
}

function parseService(value: unknown, path: string): ServiceOperations {
  if (!isRecord(value) || typeof value.name !== "string" || !isRecord(value.operations)) throw invalid(path);
  const operations: ServiceOperations["operations"] = {};
  for (const level of levels) {
    const count = value.operations[level];
    if (count === undefined) continue;
    if (typeof count !== "number" || !Number.isInteger(count) || count < 0) throw invalid(path);
    operations[level] = count;
  }
  return { name: value.name, operations };
}

export function createAdminStatusApi(fetchFn: Fetch): StatusApi {
  async function request(path: string, accept: readonly number[]): Promise<{ status: number; body: unknown }> {
    let response: Response;
    try {
      response = await fetchFn(path, {
        headers: { Accept: "application/json" },
        credentials: "same-origin",
        cache: "no-store",
        redirect: "error",
      });
    } catch {
      throw new ApiError("unreachable", "Can't reach the admin API. Check that NexusStack is running with nexus up.");
    }
    if (response.status === 401) {
      throw new ApiError(
        "unauthorized",
        "The admin API needs you to sign in, and dashboard sign-in isn't built yet, so this can't be shown.",
      );
    }
    if (response.status === 403) {
      throw new ApiError("forbidden", "The admin API refused this request because the page's address isn't allowed.");
    }
    if (!accept.includes(response.status)) {
      throw new ApiError("failed", `The admin API returned an error (HTTP ${response.status}).`);
    }
    try {
      return { status: response.status, body: await response.json() };
    } catch {
      throw invalid(path);
    }
  }

  return {
    source: "live",

    async getHealth() {
      const { body } = await request("/health", [200]);
      if (!isRecord(body) || body.status !== "ok") throw invalid("/health");
    },

    async getReadiness(): Promise<Readiness> {
      const { status, body } = await request("/ready", [200, 503]);
      if (!isRecord(body)) throw invalid("/ready");
      if (status === 200 && body.status === "ready") return { ready: true };
      if (status === 503 && body.status === "degraded" && isStringArray(body.failing)) {
        return { ready: false, failing: body.failing };
      }
      throw invalid("/ready");
    },

    async getStatus(): Promise<AdminStatus> {
      const path = "/api/v1/status";
      const { body } = await request(path, [200]);
      if (!isRecord(body) || !Array.isArray(body.services) || !isStringArray(body.degraded)) throw invalid(path);
      return { services: body.services.map((s) => parseService(s, path)), degraded: body.degraded };
    },
  };
}
