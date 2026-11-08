// The dashboard's only view of the server. Screens depend on these types, never on fetch
// or on a particular implementation.

/** Where a piece of data comes from. "example" data is never from a running instance. */
export type DataSource = "live" | "example";

// ---- Admin API status. A real implementation exists: see admin.ts. ----

export type CoverageLevel = "full" | "partial" | "stub" | "none";

export interface ServiceOperations {
  name: string;
  /** How many of the service's operations are at each level. Missing levels mean zero. */
  operations: Partial<Record<CoverageLevel, number>>;
}

export interface AdminStatus {
  services: ServiceOperations[];
  /** Background tasks that keep failing. */
  degraded: string[];
}

export type Readiness = { ready: true } | { ready: false; failing: string[] };

export interface StatusApi {
  readonly source: DataSource;
  /** Resolves when the instance is alive. */
  getHealth(): Promise<void>;
  getReadiness(): Promise<Readiness>;
  getStatus(): Promise<AdminStatus>;
}

// ---- Resources. No server implementation exists yet, so only the mock provides these. ----

export type ScreenId = "overview" | "s3" | "dynamodb" | "sqs" | "lambda" | "traces" | "logs" | "snapshots" | "security";

export type ServiceState = "Running" | "Needs attention" | "Idle" | "Off";

export interface ServiceSummary {
  name: string;
  state: ServiceState;
  resources: string;
  requestsLastHour: number;
  coverage: "Full" | "Partial";
  /** The screen that manages this service, if the dashboard has one. */
  screen?: ScreenId;
}

export interface DeadLetterAlert {
  queue: string;
  messages: number;
  maxReceives: number;
}

export interface Overview {
  servicesRunning: number;
  servicesTotal: number;
  resources: number;
  requestsLastHour: number;
  storageUsedBytes: number;
  storageLimitBytes: number;
  alerts: DeadLetterAlert[];
  services: ServiceSummary[];
}

export type ResourceKind = "bucket" | "table" | "queue" | "function";

export interface Resource {
  name: string;
  kind: ResourceKind;
}

export interface S3Object {
  key: string;
  sizeBytes: number;
  lastModified: string;
  contentType: string;
  etag: string;
  encryption: string;
  /** Text content to show, or null for a binary file. Always displayed as text. */
  previewText: string | null;
  /** The object's website redirect location, exactly as stored. */
  redirect?: string;
}

export interface Table {
  name: string;
  partitionKey: string;
  sortKey?: string;
  /** Attributes shown as columns, keys first. */
  columns: string[];
  indexes: string[];
  streamTarget?: string;
  expiry: boolean;
}

export type Item = Record<string, string>;

export interface Queue {
  name: string;
  type: "Standard" | "FIFO";
  waiting: number;
  inFlight: number;
  deadLetter: boolean;
}

export interface QueueMessage {
  id: string;
  sentAt: string;
  receiveCount: number;
  body: string;
}

export interface LambdaFunction {
  name: string;
  runtime: string;
  warm: number;
  runsLastHour: number;
}

export interface FunctionRun {
  id: string;
  functionName: string;
  startedAt: string;
  durationMs: number;
  outcome: "Succeeded" | "Failed" | "Timed out";
  warmStart: boolean;
}

export interface Span {
  id: string;
  service: string;
  operation: string;
  startMs: number;
  durationMs: number;
  depth: number;
}

export interface Trace {
  name: string;
  durationMs: number;
  spans: Span[];
}

export type LogLevel = "Info" | "Warn" | "Error";

export interface LogEntry {
  id: string;
  at: string;
  level: LogLevel;
  service: string;
  message: string;
}

export interface Snapshot {
  name: string;
  savedAt: string;
  sizeBytes: number;
}

export interface Protection {
  name: string;
  status: "On" | "Off" | "Blocked" | "Allowed";
  safe: boolean;
}

export interface IamAudit {
  mode: "audit" | "enforce";
  wouldDenyLastHour: number;
  example: { action: string; resource: string; role: string; missing: string } | null;
}

export interface SecurityReport {
  protections: Protection[];
  iam: IamAudit;
}

export interface ActivityEntry {
  id: string;
  at: string;
  action: string;
  actor: string;
}

/**
 * Where resource data comes from: the example mock, or nowhere, because the server doesn't
 * provide it yet. A live build never shows example data.
 */
export type ResourceSource = "example" | "unavailable";

export interface ResourceApi {
  readonly source: ResourceSource;
  getAccount(): Promise<{ region: string; account: string }>;
  getOverview(): Promise<Overview>;
  listResources(): Promise<Resource[]>;

  listBuckets(): Promise<string[]>;
  listObjects(bucket: string): Promise<S3Object[]>;
  uploadObject(bucket: string): Promise<S3Object>;
  deleteObject(bucket: string, key: string): Promise<void>;

  listTables(): Promise<Table[]>;
  /** Items in a table, or only those whose partition key equals partitionValue. */
  queryItems(table: string, partitionValue?: string): Promise<Item[]>;
  /** Adds an item, failing if one with the same key exists. */
  createItem(table: string, item: Item): Promise<Item>;
  /** Replaces an existing item. */
  updateItem(table: string, item: Item): Promise<Item>;

  listQueues(): Promise<Queue[]>;
  listMessages(queue: string): Promise<QueueMessage[]>;
  sendMessage(queue: string, body: string): Promise<QueueMessage>;
  /** Deletes every waiting message and returns how many there were. */
  purgeQueue(queue: string): Promise<number>;

  listFunctions(): Promise<LambdaFunction[]>;
  listRuns(): Promise<FunctionRun[]>;

  getLatestTrace(): Promise<Trace>;
  listLogs(): Promise<LogEntry[]>;

  listSnapshots(): Promise<Snapshot[]>;
  saveSnapshot(): Promise<Snapshot>;
  restoreSnapshot(name: string): Promise<void>;

  getSecurity(): Promise<SecurityReport>;
  listActivity(): Promise<ActivityEntry[]>;
}

export interface DashboardApi {
  status: StatusApi;
  resources: ResourceApi;
}

/** A request the server refused or couldn't answer, described for the user. */
export class ApiError extends Error {
  readonly reason: ApiErrorReason;

  constructor(reason: ApiErrorReason, message: string) {
    super(message);
    this.name = "ApiError";
    this.reason = reason;
  }
}

export type ApiErrorReason =
  | "unauthorized"
  | "forbidden"
  | "unreachable"
  | "invalid"
  | "failed"
  | "conflict"
  | "not-found"
  // The server doesn't provide this data to the dashboard yet.
  | "unavailable";
