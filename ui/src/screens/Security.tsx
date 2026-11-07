import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { DataTable } from "../components/DataTable.tsx";
import { CodeBlock, ListFilter, Loaded, PageHead, Panel, PanelHead, PanelTitle, Pill } from "../components/ui.tsx";
import { useApi } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatClock, formatCount, plural } from "../lib/format.ts";

export function SecurityScreen() {
  const api = useApi();
  const report = useQuery({ queryKey: ["security"], queryFn: () => api.resources.getSecurity() });
  const activity = useQuery({ queryKey: ["activity"], queryFn: () => api.resources.listActivity() });
  const [filter, setFilter] = useState("");
  const [activityFilter, setActivityFilter] = useState("");

  return (
    <>
      <PageHead
        title="Security"
        subtitle="How this instance is protected, and what has changed."
        sourceNote="These are example settings, not this instance's. Don't rely on them. The activity log lists changes made in this tab."
      />
      <Loaded query={report}>
        {({ protections, iam }) => (
          <div className="grid items-start gap-5 wide:grid-cols-2">
            <Panel label="Protection">
              <PanelHead>
                <PanelTitle>Protection</PanelTitle>
                <ListFilter label="Filter" value={filter} onChange={setFilter} />
              </PanelHead>
              <DataTable
                label="Protection"
                grid="grid-cols-[minmax(0,1fr)_auto]"
                rows={filterRows(protections, filter, (p) => [p.name, p.status])}
                rowKey={(p) => p.name}
                empty="No protections match this filter. Clear it to see them all."
                columns={[
                  { header: "Protection", cell: (p) => p.name },
                  { header: "Status", cell: (p) => <Pill tone={p.safe ? "good" : "crit"}>{p.status}</Pill> },
                ]}
              />
            </Panel>
            <Panel label="IAM checks">
              <PanelHead>
                <PanelTitle>IAM checks</PanelTitle>
                {iam.mode === "audit" ? <Pill tone="warn">Audit mode</Pill> : <Pill tone="good">Enforced</Pill>}
              </PanelHead>
              <div className="flex flex-col gap-3 p-4">
                <p>
                  {iam.wouldDenyLastHour === 0
                    ? "No calls in the last hour would be denied."
                    : iam.mode === "audit"
                      ? `${plural(iam.wouldDenyLastHour, "call", "calls")} in the last hour would be denied under enforcement. They were allowed, so nothing is broken yet.`
                      : `Calls denied in the last hour: ${formatCount(iam.wouldDenyLastHour)}.`}
                </p>
                {iam.example ? (
                  <CodeBlock label="Example of a call that would be denied">
                    {`${iam.example.action} on ${iam.example.resource}\nRole: ${iam.example.role}\nMissing: ${iam.example.missing}`}
                  </CodeBlock>
                ) : null}
              </div>
            </Panel>
          </div>
        )}
      </Loaded>
      <Panel label="Activity log">
        <PanelHead>
          <PanelTitle>Activity log</PanelTitle>
          <span className="text-sm text-muted">Changes made from this dashboard</span>
          <ListFilter label="Filter activity" value={activityFilter} onChange={setActivityFilter} />
        </PanelHead>
        <Loaded query={activity}>
          {(list) => (
            <DataTable
              label="Activity log"
              grid="grid-cols-[96px_minmax(160px,1.5fr)_minmax(110px,1fr)] min-w-[440px]"
              rows={filterRows(list, activityFilter, (a) => [a.action, a.actor])}
              rowKey={(a) => a.id}
              empty={
                list.length === 0
                  ? "Nothing has changed yet. Changes you make in the dashboard appear here."
                  : "No activity matches this filter. Clear it to see everything."
              }
              columns={[
                { header: "Time", cell: (a) => <span className="font-mono text-sm text-muted">{formatClock(a.at, new Date())}</span> },
                { header: "Action", cell: (a) => a.action },
                { header: "Who", cell: (a) => <span className="text-muted">{a.actor}</span> },
              ]}
            />
          )}
        </Loaded>
      </Panel>
    </>
  );
}
