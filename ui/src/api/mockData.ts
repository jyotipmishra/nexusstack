// EXAMPLE DATA. None of this comes from a running NexusStack instance. It matches the
// approved dashboard design and stands in until the admin API has these endpoints.
import type {
  ActivityEntry,
  AdminStatus,
  FunctionRun,
  Item,
  LambdaFunction,
  LogEntry,
  Queue,
  QueueMessage,
  Readiness,
  S3Object,
  SecurityReport,
  ServiceSummary,
  Snapshot,
  Table,
  Trace,
} from "./types.ts";

export interface MockState {
  status: { healthy: boolean; readiness: Readiness; admin: AdminStatus };
  region: string;
  account: string;
  resources: number;
  storageUsedBytes: number;
  storageLimitBytes: number;
  services: ServiceSummary[];
  buckets: Record<string, S3Object[]>;
  tables: { table: Table; items: Item[] }[];
  queues: { queue: Omit<Queue, "waiting">; maxReceives: number; messages: QueueMessage[] }[];
  functions: LambdaFunction[];
  runs: FunctionRun[];
  trace: Trace;
  logs: LogEntry[];
  snapshots: Snapshot[];
  security: SecurityReport;
  activity: ActivityEntry[];
}

const KB = 1024;
const MB = 1024 * KB;
const GB = 1024 * MB;

/** Returns a time relative to now: daysAgo days back, at the given local time. */
export function timeAt(now: Date, daysAgo: number, hours: number, minutes: number): string {
  const d = new Date(now);
  d.setDate(d.getDate() - daysAgo);
  d.setHours(hours, minutes, 0, 0);
  return d.toISOString();
}

export function exampleSeed(now: Date): MockState {
  const t = (daysAgo: number, h: number, m: number) => timeAt(now, daysAgo, h, m);
  const ago = (minutes: number, seconds = 0) => new Date(now.getTime() - (minutes * 60 + seconds) * 1000).toISOString();

  const binary = null;
  const orderMessages: QueueMessage[] = Array.from({ length: 12 }, (_, i) => ({
    id: `m-orders-${String(i + 1).padStart(2, "0")}`,
    sentAt: ago(12 - i),
    receiveCount: 0,
    body: JSON.stringify({ orderId: `o-${1043 + i}`, action: "create" }),
  }));

  return {
    status: {
      healthy: true,
      readiness: { ready: true },
      admin: {
        services: [{ name: "sqs", operations: { full: 9, partial: 4, stub: 3, none: 7 } }],
        degraded: [],
      },
    },
    region: "us-east-1",
    account: "000000000000",
    resources: 28,
    storageUsedBytes: 2.4 * GB,
    storageLimitBytes: 20 * GB,
    services: [
      { name: "S3", state: "Running", resources: "3 buckets", requestsLastHour: 1204, coverage: "Full", screen: "s3" },
      { name: "DynamoDB", state: "Running", resources: "2 tables", requestsLastHour: 3418, coverage: "Full", screen: "dynamodb" },
      { name: "SQS", state: "Running", resources: "3 queues", requestsLastHour: 982, coverage: "Full", screen: "sqs" },
      { name: "Lambda", state: "Running", resources: "5 functions", requestsLastHour: 641, coverage: "Partial", screen: "lambda" },
      { name: "SNS", state: "Running", resources: "2 topics", requestsLastHour: 118, coverage: "Partial" },
      { name: "STS", state: "Running", resources: "None", requestsLastHour: 64, coverage: "Full" },
      { name: "IAM", state: "Running", resources: "12 policies", requestsLastHour: 96, coverage: "Partial" },
      { name: "EventBridge", state: "Idle", resources: "1 bus", requestsLastHour: 0, coverage: "Partial" },
      { name: "RDS", state: "Off", resources: "None", requestsLastHour: 0, coverage: "Partial" },
    ],
    buckets: {
      "invoices-dev": [
        {
          key: "invoices/2026-11.pdf",
          sizeBytes: 214 * KB,
          lastModified: ago(40),
          contentType: "application/pdf",
          etag: "9b1f0c44e2a7",
          encryption: "SSE-KMS",
          previewText: binary,
        },
        {
          key: "invoices/2026-10.pdf",
          sizeBytes: 198 * KB,
          lastModified: t(8, 18, 3),
          contentType: "application/pdf",
          etag: "41c7de03ab19",
          encryption: "SSE-KMS",
          previewText: binary,
        },
        {
          key: "exports/customers.csv",
          sizeBytes: 48 * KB,
          lastModified: ago(302),
          contentType: "text/csv",
          etag: "e07ab2915dc3",
          encryption: "SSE-S3",
          previewText: "id,name,plan\n1001,Example Co,team\n1002,Sample Ltd,free",
        },
        {
          key: "reports/summary.html",
          sizeBytes: 12 * KB,
          lastModified: t(1, 16, 55),
          contentType: "text/html",
          etag: "7fa3320c18be",
          encryption: "SSE-S3",
          previewText: '<h1>Monthly summary</h1>\n<script src="chart.js"></script>',
          redirect: "https://example.com/reports/summary",
        },
      ],
      "assets-local": [
        {
          key: "logo.svg",
          sizeBytes: 4 * KB,
          lastModified: t(6, 10, 12),
          contentType: "image/svg+xml",
          etag: "2d90bb41f7c6",
          encryption: "SSE-S3",
          previewText: '<svg xmlns="http://www.w3.org/2000/svg">...</svg>',
        },
        {
          key: "styles/site.css",
          sizeBytes: 31 * KB,
          lastModified: t(6, 10, 12),
          contentType: "text/css",
          etag: "83e5fa02d1b7",
          encryption: "SSE-S3",
          previewText: "body { margin: 0; }",
        },
      ],
      "lambda-artifacts": [
        {
          key: "create-order/v12.zip",
          sizeBytes: 3.2 * MB,
          lastModified: ago(194),
          contentType: "application/zip",
          etag: "c4d18e7702fa",
          encryption: "SSE-S3",
          previewText: binary,
        },
      ],
    },
    tables: [
      {
        table: {
          name: "orders",
          partitionKey: "customerId",
          sortKey: "orderId",
          columns: ["customerId", "orderId", "status", "total"],
          indexes: ["status-index"],
          streamTarget: "order-events",
          expiry: false,
        },
        items: [
          { customerId: "cust-1001", orderId: "o-1042", status: "paid", total: "$84.00" },
          { customerId: "cust-1001", orderId: "o-1039", status: "shipped", total: "$19.50" },
          { customerId: "cust-1002", orderId: "o-1041", status: "pending", total: "$240.00" },
          { customerId: "cust-1007", orderId: "o-1033", status: "refunded", total: "$12.25" },
        ],
      },
      {
        table: {
          name: "customers",
          partitionKey: "customerId",
          columns: ["customerId", "name", "plan", "region"],
          indexes: [],
          expiry: false,
        },
        items: [
          { customerId: "cust-1001", name: "Example Co", plan: "team", region: "us-east-1" },
          { customerId: "cust-1002", name: "Sample Ltd", plan: "free", region: "eu-west-1" },
          { customerId: "cust-1007", name: "Demo Group", plan: "team", region: "us-east-1" },
        ],
      },
    ],
    queues: [
      { queue: { name: "orders", type: "FIFO", inFlight: 2, deadLetter: false }, maxReceives: 5, messages: orderMessages },
      {
        queue: { name: "orders-dlq", type: "Standard", inFlight: 0, deadLetter: true },
        maxReceives: 5,
        messages: [1038, 1036, 1035, 1031].map((order, i) => ({
          id: `m-dlq-${i + 1}`,
          sentAt: ago(i, 55),
          receiveCount: 5,
          body: JSON.stringify({ orderId: `o-${order}`, action: "create" }),
        })),
      },
      { queue: { name: "notifications", type: "Standard", inFlight: 0, deadLetter: false }, maxReceives: 5, messages: [] },
    ],
    functions: [
      { name: "create-order", runtime: "Node.js 24", warm: 2, runsLastHour: 412 },
      { name: "send-receipt", runtime: "Python 3.13", warm: 1, runsLastHour: 198 },
      { name: "resize-image", runtime: "Go", warm: 0, runsLastHour: 31 },
      { name: "nightly-report", runtime: "Java 21", warm: 0, runsLastHour: 0 },
      { name: "check-webhook", runtime: "LLRT", warm: 0, runsLastHour: 0 },
    ],
    runs: [
      { id: "r-8fd2", functionName: "create-order", startedAt: ago(0, 55), durationMs: 3000, outcome: "Timed out", warmStart: true },
      { id: "r-8fd1", functionName: "send-receipt", startedAt: ago(2, 16), durationMs: 38, outcome: "Succeeded", warmStart: true },
      { id: "r-8fcf", functionName: "create-order", startedAt: ago(3, 58), durationMs: 77, outcome: "Succeeded", warmStart: true },
      { id: "r-8fc4", functionName: "resize-image", startedAt: ago(19, 29), durationMs: 412, outcome: "Succeeded", warmStart: false },
      { id: "r-8fb9", functionName: "create-order", startedAt: ago(24, 48), durationMs: 95, outcome: "Failed", warmStart: false },
    ],
    trace: {
      name: "POST /orders",
      durationMs: 84,
      spans: [
        { id: "s1", service: "API Gateway", operation: "POST /orders", startMs: 0, durationMs: 84, depth: 0 },
        { id: "s2", service: "Lambda", operation: "create-order", startMs: 3, durationMs: 77, depth: 1 },
        { id: "s3", service: "DynamoDB", operation: "PutItem", startMs: 12, durationMs: 7, depth: 2 },
        { id: "s4", service: "S3", operation: "PutObject", startMs: 22, durationMs: 37, depth: 2 },
        { id: "s5", service: "SQS", operation: "SendMessage", startMs: 62, durationMs: 6, depth: 2 },
      ],
    },
    logs: [
      { id: "l6", at: ago(0, 52), level: "Error", service: "Lambda", message: "create-order: timed out after 3.00 s (request 8fd2)" },
      { id: "l5", at: ago(0, 55), level: "Warn", service: "SQS", message: "orders-dlq received message after 5 failed attempts" },
      { id: "l4", at: ago(1, 3), level: "Info", service: "DynamoDB", message: "PutItem orders customerId=cust-1001 (4 ms)" },
      { id: "l3", at: ago(1, 3), level: "Info", service: "S3", message: "PutObject invoices-dev/invoices/2026-11.pdf (214 KB)" },
      { id: "l2", at: ago(1, 29), level: "Warn", service: "IAM", message: "Audit: order-worker would be denied s3:DeleteObject" },
      { id: "l1", at: ago(2, 16), level: "Info", service: "Lambda", message: "send-receipt: reused warm container, 38 ms" },
    ],
    snapshots: [
      { name: "before-migration", savedAt: ago(20), sizeBytes: 184 * MB },
      { name: "seed-data", savedAt: t(4, 10, 30), sizeBytes: 96 * MB },
      { name: "clean-install", savedAt: t(7, 8, 12), sizeBytes: 2 * MB },
    ],
    security: {
      protections: [
        { name: "Reachable only from this machine", status: "On", safe: true },
        { name: "Dashboard sign-in required", status: "On", safe: true },
        { name: "Requests from other websites blocked", status: "On", safe: true },
        { name: "Credentials removed from logs", status: "On", safe: true },
        { name: "Privileged containers", status: "Blocked", safe: true },
        { name: "Outbound internet from functions", status: "Blocked", safe: true },
      ],
      iam: {
        mode: "audit",
        wouldDenyLastHour: 3,
        example: { action: "s3:DeleteObject", resource: "invoices-dev/*", role: "order-worker", missing: "Allow statement" },
      },
    },
    activity: [
      { id: "a3", at: ago(19, 49), action: "Saved snapshot before-migration", actor: "Local admin" },
      { id: "a2", at: ago(154, 30), action: "Set IAM checks to audit mode", actor: "Local admin" },
      { id: "a1", at: ago(306, 58), action: "Signed in to the dashboard", actor: "Local admin" },
    ],
  };
}
