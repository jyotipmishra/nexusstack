import { describe, expect, it, vi } from "vitest";
import { createAdminStatusApi } from "./admin.ts";
import { shouldRetry } from "./retry.ts";
import { ApiError } from "./types.ts";

describe("retries", () => {
  it("retry twice when the server is unreachable or failing, or the error is unknown", () => {
    for (const error of [new ApiError("unreachable", ""), new ApiError("failed", ""), new Error("?")]) {
      expect(shouldRetry(0, error)).toBe(true);
      expect(shouldRetry(1, error)).toBe(true);
      expect(shouldRetry(2, error)).toBe(false);
    }
  });

  it("don't retry a refusal or a malformed response", () => {
    for (const reason of ["unauthorized", "forbidden", "invalid", "conflict", "not-found"] as const) {
      expect(shouldRetry(0, new ApiError(reason, ""))).toBe(false);
    }
  });
});

function respond(status: number, body: unknown) {
  return vi.fn<(path: string, init: RequestInit) => Promise<Response>>(() =>
    Promise.resolve(new Response(typeof body === "string" ? body : JSON.stringify(body), { status })),
  );
}

async function failure(promise: Promise<unknown>): Promise<ApiError> {
  const error = await promise.then(
    () => null,
    (e: unknown) => e,
  );
  expect(error).toBeInstanceOf(ApiError);
  return error as ApiError;
}

describe("admin status API", () => {
  it("reports itself as live data", () => {
    expect(createAdminStatusApi(respond(200, {})).source).toBe("live");
  });

  it("calls the same origin and never sends a token", async () => {
    const fetch = respond(200, { status: "ok" });
    await createAdminStatusApi(fetch).getHealth();
    const [path, init] = fetch.mock.calls[0]!;
    expect(path).toBe("/health");
    expect(init.credentials).toBe("same-origin");
    expect(new Headers(init.headers).has("Authorization")).toBe(false);
  });

  it("accepts a healthy response and rejects any other body", async () => {
    await expect(createAdminStatusApi(respond(200, { status: "ok" })).getHealth()).resolves.toBeUndefined();
    expect((await failure(createAdminStatusApi(respond(200, { status: "nope" })).getHealth())).reason).toBe("invalid");
    expect((await failure(createAdminStatusApi(respond(200, ["ok"])).getHealth())).reason).toBe("invalid");
  });

  it("reads readiness, including a degraded instance's failing tasks", async () => {
    await expect(createAdminStatusApi(respond(200, { status: "ready" })).getReadiness()).resolves.toEqual({ ready: true });
    await expect(createAdminStatusApi(respond(503, { status: "degraded", failing: ["sqs", "outbox"] })).getReadiness()).resolves.toEqual({
      ready: false,
      failing: ["sqs", "outbox"],
    });
  });

  it.each([
    [200, { status: "degraded", failing: [] }],
    [503, { status: "degraded", failing: [1] }],
    [503, { status: "ready" }],
    [200, "null"],
  ])("rejects an inconsistent readiness response (%d %j)", async (status, body) => {
    expect((await failure(createAdminStatusApi(respond(status, body)).getReadiness())).reason).toBe("invalid");
  });

  it("reads service coverage, ignoring levels it doesn't know", async () => {
    const api = createAdminStatusApi(
      respond(200, { services: [{ name: "sqs", operations: { full: 9, partial: 4, someday: 2 } }], degraded: ["outbox"] }),
    );
    await expect(api.getStatus()).resolves.toEqual({
      services: [{ name: "sqs", operations: { full: 9, partial: 4 } }],
      degraded: ["outbox"],
    });
  });

  it.each([
    { services: "sqs", degraded: [] },
    { services: [], degraded: "none" },
    { services: ["sqs"], degraded: [] },
    { services: [{ name: 7, operations: {} }], degraded: [] },
    { services: [{ name: "sqs", operations: [] }], degraded: [] },
    { services: [{ name: "sqs", operations: { full: -1 } }], degraded: [] },
    { services: [{ name: "sqs", operations: { full: 1.5 } }], degraded: [] },
    { services: [{ name: "sqs", operations: { full: "9" } }], degraded: [] },
  ])("rejects a malformed status response %j", async (body) => {
    const error = await failure(createAdminStatusApi(respond(200, body)).getStatus());
    expect(error.reason).toBe("invalid");
    expect(error.message).toContain("/api/v1/status");
  });

  it("explains that sign-in isn't built when the server wants a token", async () => {
    const error = await failure(createAdminStatusApi(respond(401, { message: "A valid admin token is required." })).getStatus());
    expect(error.reason).toBe("unauthorized");
    expect(error.message).toMatch(/sign-in isn't built yet/);
  });

  it("explains a refused Host or Origin", async () => {
    expect((await failure(createAdminStatusApi(respond(403, "refused")).getStatus())).reason).toBe("forbidden");
  });

  it("reports other errors with their status code", async () => {
    const error = await failure(createAdminStatusApi(respond(500, "boom")).getHealth());
    expect(error.reason).toBe("failed");
    expect(error.message).toContain("HTTP 500");
  });

  it("reports a response that isn't JSON", async () => {
    expect((await failure(createAdminStatusApi(respond(200, "<html>")).getHealth())).reason).toBe("invalid");
  });

  it("reports an unreachable server", async () => {
    const api = createAdminStatusApi(() => Promise.reject(new TypeError("Failed to fetch")));
    const error = await failure(api.getReadiness());
    expect(error.reason).toBe("unreachable");
    expect(error.message).toMatch(/nexus up/);
  });
});
