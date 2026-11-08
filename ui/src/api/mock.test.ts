import { describe, expect, it, vi } from "vitest";
import { hostileSeed, payloads } from "./hostileData.ts";
import { createApi } from "./index.ts";
import { createMockApi } from "./mock.ts";
import { exampleSeed } from "./mockData.ts";
import { ApiError } from "./types.ts";
import { createUnavailableResources } from "./unavailable.ts";

const now = new Date(2026, 10, 8, 14, 22, 0);
const later = new Date(2026, 10, 8, 15, 0, 0);
const mock = () => createMockApi(exampleSeed(now), () => later).resources;

async function reason(promise: Promise<unknown>) {
  const error = await promise.then(
    () => null,
    (e: unknown) => e,
  );
  expect(error).toBeInstanceOf(ApiError);
  return (error as ApiError).reason;
}

describe("mock API", () => {
  it("labels everything it returns as example data", () => {
    const api = createMockApi(exampleSeed(now));
    expect(api.resources.source).toBe("example");
    expect(api.status.source).toBe("example");
  });

  it("matches the design's overview figures", async () => {
    const o = await mock().getOverview();
    expect(o).toMatchObject({ servicesRunning: 7, servicesTotal: 9, resources: 28, requestsLastHour: 6523 });
    expect(o.alerts).toEqual([{ queue: "orders-dlq", messages: 4, maxReceives: 5 }]);
    expect(o.services.find((s) => s.name === "SQS")?.state).toBe("Needs attention");
  });

  it("clears the dead-letter alert once the queue is purged", async () => {
    const api = mock();
    await expect(api.purgeQueue("orders-dlq")).resolves.toBe(4);
    const o = await api.getOverview();
    expect(o.alerts).toEqual([]);
    expect(o.services.find((s) => s.name === "SQS")?.state).toBe("Running");
  });

  it("returns copies, so callers can't change its state", async () => {
    const api = mock();
    (await api.listBuckets()).push("sneaky");
    expect(await api.listBuckets()).toEqual(["invoices-dev", "assets-local", "lambda-artifacts"]);
  });

  it("lists every resource for search", async () => {
    const list = await mock().listResources();
    expect(list).toHaveLength(13);
    expect(list).toContainEqual({ name: "orders", kind: "table" });
    expect(list).toContainEqual({ name: "orders", kind: "queue" });
  });

  it("records each change in the activity log, newest first", async () => {
    const api = mock();
    await api.uploadObject("invoices-dev");
    await api.deleteObject("invoices-dev", "invoices/2026-10.pdf");
    await api.createItem("orders", { customerId: "cust-9", orderId: "o-1", status: "new", total: "$1.00" });
    await api.updateItem("customers", { customerId: "cust-1001", name: "Renamed", plan: "team", region: "us-east-1" });
    await api.sendMessage("orders", "hello");
    await api.purgeQueue("notifications");
    await api.saveSnapshot();
    await api.restoreSnapshot("seed-data");
    const actions = (await api.listActivity()).map((a) => a.action);
    expect(actions.slice(0, 8)).toEqual([
      "Restored snapshot seed-data",
      "Saved snapshot snapshot-1",
      "Purged notifications",
      "Sent a test message to orders",
      "Edited item cust-1001 in customers",
      "Added item cust-9 / o-1 to orders",
      "Deleted invoices/2026-10.pdf from invoices-dev",
      "Uploaded uploads/example-1.csv to invoices-dev",
    ]);
    expect((await api.listActivity())[0]).toMatchObject({ actor: "Local admin", at: later.toISOString() });
  });

  it("names uploads and snapshots in sequence", async () => {
    const api = mock();
    await api.uploadObject("assets-local");
    expect((await api.uploadObject("assets-local")).key).toBe("uploads/example-2.csv");
    await api.saveSnapshot();
    expect((await api.saveSnapshot()).name).toBe("snapshot-2");
    expect((await api.listSnapshots())[0]?.name).toBe("snapshot-2");
  });

  it("queries items by partition key", async () => {
    const api = mock();
    expect(await api.queryItems("orders", "cust-1001")).toHaveLength(2);
    expect(await api.queryItems("orders", "nobody")).toEqual([]);
    expect(await api.queryItems("orders")).toHaveLength(4);
  });

  it("refuses to add an item whose key exists, or one without a key", async () => {
    const api = mock();
    expect(await reason(api.createItem("orders", { customerId: "cust-1001", orderId: "o-1042" }))).toBe("conflict");
    expect(await reason(api.createItem("orders", { customerId: " ", orderId: "o-1" }))).toBe("invalid");
    expect(await reason(api.createItem("orders", { customerId: "cust-1" }))).toBe("invalid");
  });

  it("refuses to edit an item that doesn't exist", async () => {
    expect(await reason(mock().updateItem("orders", { customerId: "cust-1", orderId: "o-1" }))).toBe("not-found");
  });

  it("replaces an item on edit", async () => {
    const api = mock();
    await api.updateItem("orders", { customerId: "cust-1001", orderId: "o-1042", status: "refunded", total: "$84.00" });
    expect((await api.queryItems("orders", "cust-1001"))[0]?.status).toBe("refunded");
  });

  it("adds a sent message to the queue", async () => {
    const api = mock();
    const message = await api.sendMessage("notifications", "ping");
    expect(message).toMatchObject({ body: "ping", receiveCount: 0, sentAt: later.toISOString() });
    expect((await api.listQueues()).find((q) => q.name === "notifications")?.waiting).toBe(1);
    expect(await reason(api.sendMessage("notifications", "  "))).toBe("invalid");
  });

  it("reports resources that don't exist", async () => {
    const api = mock();
    expect(await reason(api.listObjects("nope"))).toBe("not-found");
    expect(await reason(api.deleteObject("invoices-dev", "nope"))).toBe("not-found");
    expect(await reason(api.queryItems("nope"))).toBe("not-found");
    expect(await reason(api.listMessages("nope"))).toBe("not-found");
    expect(await reason(api.restoreSnapshot("nope"))).toBe("not-found");
  });

  it("reports an example server that isn't responding", async () => {
    const seed = exampleSeed(now);
    seed.status.healthy = false;
    expect(await reason(createMockApi(seed).status.getHealth())).toBe("unreachable");
    await expect(createMockApi(exampleSeed(now)).status.getHealth()).resolves.toBeUndefined();
  });

  it("places hostile payloads in every kind of stored data", () => {
    const seed = hostileSeed(now);
    const text = JSON.stringify(seed);
    for (const payload of Object.values(payloads)) expect(text).toContain(JSON.stringify(payload).slice(1, -1));
  });
});

describe("createApi", () => {
  it("uses only example data by default", async () => {
    const api = createApi();
    expect(api.status.source).toBe("example");
    expect(api.resources.source).toBe("example");
    expect(JSON.stringify(await api.resources.listLogs())).not.toContain("__nexusXss");
  });

  it("seeds script payloads in the hostile test build", async () => {
    vi.stubEnv("MODE", "hostile");
    expect(JSON.stringify(await createApi().resources.listLogs())).toContain("__nexusXss");
  });

  it("reads server status from the admin API in a live build, with no example data", async () => {
    vi.stubEnv("VITE_NEXUS_API", "live");
    const fetch = vi.fn(() => Promise.resolve(new Response(JSON.stringify({ status: "ok" }))));
    vi.stubGlobal("fetch", fetch);
    const api = createApi();
    expect(api.status.source).toBe("live");
    expect(api.resources.source).toBe("unavailable");
    await api.status.getHealth();
    expect(fetch).toHaveBeenCalledWith("/health", expect.objectContaining({ credentials: "same-origin" }));
    expect(await reason(api.resources.listQueues())).toBe("unavailable");
    vi.unstubAllGlobals();
  });
});

describe("unavailable resources", () => {
  it("refuse every call, naming what the server doesn't provide yet", async () => {
    const api = createUnavailableResources();
    expect(api.source).toBe("unavailable");
    const methods = Object.entries(api).filter((entry): entry is [string, () => Promise<unknown>] => typeof entry[1] === "function");
    expect(methods).toHaveLength(24);
    for (const [, call] of methods) {
      const error = await call().then(
        () => null,
        (e: unknown) => e,
      );
      expect(error).toBeInstanceOf(ApiError);
      expect((error as ApiError).reason).toBe("unavailable");
      expect((error as ApiError).message).toMatch(/^NexusStack doesn't provide .+ to the dashboard yet\.$/);
    }
    await expect(api.listQueues()).rejects.toThrow("NexusStack doesn't provide queues to the dashboard yet.");
  });
});
