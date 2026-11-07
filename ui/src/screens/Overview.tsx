import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { type CoverageLevel, type ServiceState, type ServiceSummary, type StatusApi } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import {
  Button,
  errorMessage,
  Kv,
  ListFilter,
  Loaded,
  Note,
  PageHead,
  Panel,
  PanelHead,
  PanelTitle,
  Pill,
  SourceTag,
  Tag,
  type Tone,
} from "../components/ui.tsx";
import { useApi, useChange } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatBytes, formatCount, plural } from "../lib/format.ts";
import { hrefFor, navigate, requestFocusFor } from "../routes.ts";

const stateTone: Record<ServiceState, Tone> = { Running: "good", "Needs attention": "warn", Idle: "idle", Off: "idle" };

export function OverviewScreen() {
  const api = useApi();
  const overview = useQuery({ queryKey: ["overview"], queryFn: () => api.resources.getOverview() });
  const { run, pending } = useChange("overview");
  const [filter, setFilter] = useState("");
  const live = api.status.source === "live";

  return (
    <>
      <PageHead
        title="Overview"
        subtitle="Your local cloud at a glance. Requests stay on this machine."
        sourceNote={live ? "Server status is live from the admin API. Everything else on this page is example data." : undefined}
        actions={
          <Button disabled={pending} onClick={() => void run(async () => `Saved snapshot ${(await api.resources.saveSnapshot()).name}.`)}>
            Save snapshot
          </Button>
        }
      />
      <Loaded query={overview}>
        {(o) => (
          <>
            <dl className="m-0 grid grid-cols-2 rounded-panel border border-line bg-panel wide:grid-cols-4">
              {[
                [`${o.servicesRunning} of ${o.servicesTotal}`, "services running"],
                [formatCount(o.resources), "resources"],
                [formatCount(o.requestsLastHour), "requests in the last hour"],
                [formatBytes(o.storageUsedBytes), `of ${formatBytes(o.storageLimitBytes)} storage used`],
              ].map(([value, label]) => (
                <div
                  key={label}
                  className="flex flex-col-reverse gap-0.5 border-line px-4 py-3.5 not-last:border-r max-wide:nth-[2]:border-r-0 max-wide:nth-[-n+2]:border-b"
                >
                  <dt className="text-sm text-muted">{label}</dt>
                  <dd className="m-0 text-xl font-semibold tabular-nums">{value}</dd>
                </div>
              ))}
            </dl>
            {o.alerts.map((alert) => (
              <Note key={alert.queue} tone="warn">
                <span className="min-w-0 flex-1">
                  <b className="font-semibold">{`${alert.queue} has ${plural(alert.messages, "failed message", "failed messages")}.`}</b>{" "}
                  {`They failed processing ${alert.maxReceives} times and moved to the dead-letter queue.`}
                </span>
                <Button className="min-h-[30px]" onClick={() => navigate("sqs", alert.queue)}>
                  Inspect queue
                </Button>
              </Note>
            ))}
            <ServerPanel status={api.status} />
            <Panel>
              <PanelHead>
                <PanelTitle>Services</PanelTitle>
                <span className="text-sm text-muted">Coverage shows how closely each service matches AWS</span>
                <ListFilter label="Filter services" value={filter} onChange={setFilter} />
              </PanelHead>
              <DataTable
                label="Services"
                grid="grid-cols-[minmax(130px,1.4fr)_130px_110px_minmax(90px,1fr)_90px] min-w-[640px]"
                rows={filterRows(o.services, filter, (s) => [s.name, s.state])}
                rowKey={(s) => s.name}
                empty="No services match this filter. Clear it to see them all."
                columns={[
                  { header: "Service", cell: serviceName },
                  { header: "Status", cell: (s) => <Pill tone={stateTone[s.state]}>{s.state}</Pill> },
                  { header: "Resources", cell: (s) => <span className="text-muted">{s.resources}</span> },
                  { header: "Requests, last hour", cell: (s) => <span className="tabular-nums">{formatCount(s.requestsLastHour)}</span> },
                  { header: "Coverage", cell: (s) => <Tag>{s.coverage}</Tag> },
                ]}
              />
            </Panel>
          </>
        )}
      </Loaded>
    </>
  );
}

function serviceName(s: ServiceSummary) {
  if (!s.screen) return <span className="font-medium">{s.name}</span>;
  const screen = s.screen;
  return (
    <a href={hrefFor(screen)} onClick={() => requestFocusFor(screen)} className="font-medium text-accent-fg underline underline-offset-2">
      {s.name}
    </a>
  );
}

const levelColumns: { level: CoverageLevel; header: string }[] = [
  { level: "full", header: "Full" },
  { level: "partial", header: "Partial" },
  { level: "stub", header: "Stub" },
  { level: "none", header: "Not built" },
];

/** Health, readiness and coverage, from the admin API when the build is live. */
function ServerPanel({ status }: { status: StatusApi }) {
  const live = status.source === "live";
  const options = { refetchInterval: live ? 15_000 : false } as const;
  const health = useQuery({ queryKey: ["server", "health"], queryFn: () => status.getHealth().then(() => true), ...options });
  const readiness = useQuery({ queryKey: ["server", "ready"], queryFn: () => status.getReadiness(), ...options });
  const detail = useQuery({ queryKey: ["server", "status"], queryFn: () => status.getStatus(), ...options });

  const checking = <span className="text-muted">Checking…</span>;
  const failed = (error: unknown) => <span className="text-crit">{errorMessage(error)}</span>;

  return (
    <Panel label="Server">
      <PanelHead>
        <PanelTitle>Server</PanelTitle>
        <SourceTag source={status.source} />
      </PanelHead>
      <div className="flex flex-col gap-3 p-4">
        <Kv
          entries={[
            ["Health", health.isPending ? checking : health.isError ? failed(health.error) : <Pill tone="good">Responding</Pill>],
            [
              "Readiness",
              readiness.isPending ? (
                checking
              ) : readiness.isError ? (
                failed(readiness.error)
              ) : readiness.data.ready ? (
                <Pill tone="good">Ready</Pill>
              ) : (
                <span className="flex flex-wrap items-center gap-2">
                  <Pill tone="warn">Degraded</Pill>
                  <span className="font-mono text-sm">{readiness.data.failing.join(", ")}</span>
                </span>
              ),
            ],
            [
              "Background tasks",
              detail.isPending ? (
                checking
              ) : detail.isError ? (
                failed(detail.error)
              ) : detail.data.degraded.length === 0 ? (
                "All healthy"
              ) : (
                <span className="font-mono text-sm">{`Failing: ${detail.data.degraded.join(", ")}`}</span>
              ),
            ],
          ]}
        />
      </div>
      {detail.isSuccess ? (
        <DataTable
          label="API coverage by service"
          grid="grid-cols-[minmax(120px,1fr)_repeat(4,80px)] min-w-[460px]"
          rows={detail.data.services}
          rowKey={(s) => s.name}
          empty="The server reports no services."
          columns={[
            { header: "Service", cell: (s) => <span className="font-mono text-sm">{s.name}</span> },
            ...levelColumns.map(({ level, header }) => ({
              header,
              cell: (s: { operations: Partial<Record<CoverageLevel, number>> }) => (
                <span className="tabular-nums">{s.operations[level] ?? 0}</span>
              ),
            })),
          ]}
        />
      ) : null}
    </Panel>
  );
}
