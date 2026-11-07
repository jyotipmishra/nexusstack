// MOCK IMPLEMENTATION. It serves example data from memory, so nothing it returns comes
// from a running instance, and every change is lost on reload. Everything it reports has
// source "example", and the UI labels it that way.
import type { MockState } from "./mockData.ts";
import {
  ApiError,
  type ActivityEntry,
  type DashboardApi,
  type Item,
  type Overview,
  type Queue,
  type QueueMessage,
  type Resource,
  type ResourceApi,
  type S3Object,
  type Snapshot,
  type StatusApi,
} from "./types.ts";

const actor = "Local admin";
const MB = 1024 * 1024;

function copy<T>(value: T): Promise<T> {
  return Promise.resolve(structuredClone(value));
}

export function createMockApi(seed: MockState, now: () => Date = () => new Date()): DashboardApi {
  const state = structuredClone(seed);
  let sequence = 0;
  const nextId = (prefix: string) => `${prefix}-${++sequence}`;

  function record(action: string): void {
    const entry: ActivityEntry = { id: nextId("activity"), at: now().toISOString(), action, actor };
    state.activity.unshift(entry);
  }

  function bucketObjects(bucket: string): S3Object[] {
    const objects = state.buckets[bucket];
    if (!objects) throw new ApiError("not-found", `There's no bucket named ${bucket}.`);
    return objects;
  }

  function findTable(name: string) {
    const entry = state.tables.find((t) => t.table.name === name);
    if (!entry) throw new ApiError("not-found", `There's no table named ${name}.`);
    return entry;
  }

  function findQueue(name: string) {
    const entry = state.queues.find((q) => q.queue.name === name);
    if (!entry) throw new ApiError("not-found", `There's no queue named ${name}.`);
    return entry;
  }

  function keyOf(table: ReturnType<typeof findTable>["table"], item: Item): string[] {
    const keys = [table.partitionKey, ...(table.sortKey ? [table.sortKey] : [])];
    return keys.map((k) => {
      const value = item[k]?.trim();
      if (!value) throw new ApiError("invalid", `Every item needs a value for ${k}.`);
      return value;
    });
  }

  function sameKey(table: ReturnType<typeof findTable>["table"], a: Item, b: Item): boolean {
    return keyOf(table, a).join("\u0000") === keyOf(table, b).join("\u0000");
  }

  function queues(): Queue[] {
    return state.queues.map(({ queue, messages }) => ({ ...queue, waiting: messages.length }));
  }

  const status: StatusApi = {
    source: "example",
    getHealth: () =>
      state.status.healthy ? Promise.resolve() : Promise.reject(new ApiError("unreachable", "Example: the instance isn't responding.")),
    getReadiness: () => copy(state.status.readiness),
    getStatus: () => copy(state.status.admin),
  };

  const resources: ResourceApi = {
    source: "example",

    getOverview() {
      const alerts = state.queues
        .filter((q) => q.queue.deadLetter && q.messages.length > 0)
        .map((q) => ({ queue: q.queue.name, messages: q.messages.length, maxReceives: q.maxReceives }));
      const services = state.services.map((s) => (s.name === "SQS" && alerts.length > 0 ? { ...s, state: "Needs attention" as const } : s));
      const overview: Overview = {
        servicesRunning: services.filter((s) => s.state === "Running" || s.state === "Needs attention").length,
        servicesTotal: services.length,
        resources: state.resources,
        requestsLastHour: services.reduce((sum, s) => sum + s.requestsLastHour, 0),
        storageUsedBytes: state.storageUsedBytes,
        storageLimitBytes: state.storageLimitBytes,
        alerts,
        services,
      };
      return copy(overview);
    },

    getAccount: () => copy({ region: state.region, account: state.account }),

    listResources() {
      const list: Resource[] = [
        ...Object.keys(state.buckets).map((name) => ({ name, kind: "bucket" as const })),
        ...state.tables.map((t) => ({ name: t.table.name, kind: "table" as const })),
        ...state.queues.map((q) => ({ name: q.queue.name, kind: "queue" as const })),
        ...state.functions.map((f) => ({ name: f.name, kind: "function" as const })),
      ];
      return copy(list);
    },

    listBuckets: () => copy(Object.keys(state.buckets)),

    async listObjects(bucket) {
      return copy(bucketObjects(bucket));
    },

    async uploadObject(bucket) {
      const objects = bucketObjects(bucket);
      const count = objects.filter((o) => o.key.startsWith("uploads/example-")).length;
      const object: S3Object = {
        key: `uploads/example-${count + 1}.csv`,
        sizeBytes: 1024,
        lastModified: now().toISOString(),
        contentType: "text/csv",
        etag: "a1b2c3d4e5f6",
        encryption: "SSE-S3",
        previewText: "id,value\n1,example",
      };
      objects.push(object);
      record(`Uploaded ${object.key} to ${bucket}`);
      return copy(object);
    },

    async deleteObject(bucket, key) {
      const objects = bucketObjects(bucket);
      const index = objects.findIndex((o) => o.key === key);
      if (index < 0) throw new ApiError("not-found", `There's no file named ${key} in ${bucket}.`);
      objects.splice(index, 1);
      record(`Deleted ${key} from ${bucket}`);
    },

    listTables: () => copy(state.tables.map((t) => t.table)),

    async queryItems(table, partitionValue) {
      const entry = findTable(table);
      const items = partitionValue === undefined ? entry.items : entry.items.filter((i) => i[entry.table.partitionKey] === partitionValue);
      return copy(items);
    },

    async createItem(table, item) {
      const entry = findTable(table);
      if (entry.items.some((existing) => sameKey(entry.table, existing, item))) {
        throw new ApiError("conflict", "An item with this key already exists. Edit it instead.");
      }
      entry.items.push({ ...item });
      record(`Added item ${keyOf(entry.table, item).join(" / ")} to ${table}`);
      return copy(item);
    },

    async updateItem(table, item) {
      const entry = findTable(table);
      const index = entry.items.findIndex((existing) => sameKey(entry.table, existing, item));
      if (index < 0) throw new ApiError("not-found", "This item no longer exists.");
      entry.items[index] = { ...item };
      record(`Edited item ${keyOf(entry.table, item).join(" / ")} in ${table}`);
      return copy(item);
    },

    listQueues: () => copy(queues()),

    async listMessages(queue) {
      return copy(findQueue(queue).messages);
    },

    async sendMessage(queue, body) {
      const entry = findQueue(queue);
      if (body.trim() === "") throw new ApiError("invalid", "A message needs a body.");
      const message: QueueMessage = { id: nextId("message"), sentAt: now().toISOString(), receiveCount: 0, body };
      entry.messages.push(message);
      record(`Sent a test message to ${queue}`);
      return copy(message);
    },

    async purgeQueue(queue) {
      const entry = findQueue(queue);
      const count = entry.messages.length;
      entry.messages = [];
      record(`Purged ${queue}`);
      return count;
    },

    listFunctions: () => copy(state.functions),
    listRuns: () => copy(state.runs),
    getLatestTrace: () => copy(state.trace),
    listLogs: () => copy(state.logs),
    listSnapshots: () => copy(state.snapshots),

    saveSnapshot() {
      const count = state.snapshots.filter((s) => s.name.startsWith("snapshot-")).length;
      const snapshot: Snapshot = { name: `snapshot-${count + 1}`, savedAt: now().toISOString(), sizeBytes: 186 * MB };
      state.snapshots.unshift(snapshot);
      record(`Saved snapshot ${snapshot.name}`);
      return copy(snapshot);
    },

    async restoreSnapshot(name) {
      if (!state.snapshots.some((s) => s.name === name)) throw new ApiError("not-found", `There's no snapshot named ${name}.`);
      record(`Restored snapshot ${name}`);
    },

    getSecurity: () => copy(state.security),
    listActivity: () => copy(state.activity),
  };

  return { status, resources };
}
