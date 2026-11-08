// The resource API of a live build. The server has no endpoints for resources yet, so every
// call fails with reason "unavailable", which the UI shows as "Not available yet". A live
// build never falls back to example data, because invented figures beside real ones mislead.
import { ApiError, type ResourceApi } from "./types.ts";

type Methods = Omit<ResourceApi, "source">;

/** What each call would return, for the message "NexusStack doesn't provide ... yet". */
const provides: Record<keyof Methods, string> = {
  getAccount: "the region and account",
  getOverview: "service summaries, resource counts or alerts",
  listResources: "a list of resources to search",
  listBuckets: "buckets",
  listObjects: "files",
  uploadObject: "file uploads",
  deleteObject: "file deletion",
  listTables: "tables",
  queryItems: "table items",
  createItem: "adding items",
  updateItem: "editing items",
  listQueues: "queues",
  listMessages: "queue messages",
  sendMessage: "sending messages",
  purgeQueue: "purging queues",
  listFunctions: "functions",
  listRuns: "function runs",
  getLatestTrace: "traces",
  listLogs: "logs",
  listSnapshots: "snapshots",
  saveSnapshot: "saving snapshots",
  restoreSnapshot: "restoring snapshots",
  getSecurity: "security settings or IAM audit results",
  listActivity: "the activity log",
};

export function unavailableMessage(what: string): string {
  return `NexusStack doesn't provide ${what} to the dashboard yet.`;
}

export function createUnavailableResources(): ResourceApi {
  const methods = Object.fromEntries(
    Object.entries(provides).map(([name, what]) => [name, () => Promise.reject(new ApiError("unavailable", unavailableMessage(what)))]),
  ) as unknown as Methods;
  return { source: "unavailable", ...methods };
}
