import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import type { FunctionRun } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import { ListFilter, Loaded, Note, PageHead, Panel, PanelHead, PanelTitle, Pill, type Tone } from "../components/ui.tsx";
import { useApi } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatClock, formatCount } from "../lib/format.ts";

const outcomeTone: Record<FunctionRun["outcome"], Tone> = { Succeeded: "good", Failed: "crit", "Timed out": "crit" };

export function LambdaScreen() {
  const api = useApi();
  const functions = useQuery({ queryKey: ["lambda", "functions"], queryFn: () => api.resources.listFunctions() });
  const runs = useQuery({ queryKey: ["lambda", "runs"], queryFn: () => api.resources.listRuns() });
  const [filter, setFilter] = useState("");
  const [runFilter, setRunFilter] = useState("");

  return (
    <>
      <PageHead title="Lambda" subtitle="Functions run in isolated containers, with warm ones reused for speed." />
      <Panel label="Functions">
        <PanelHead>
          <PanelTitle>Functions</PanelTitle>
          <ListFilter label="Filter functions" value={filter} onChange={setFilter} />
        </PanelHead>
        <Loaded query={functions}>
          {(list) => (
            <DataTable
              label="Functions"
              grid="grid-cols-[minmax(150px,1.4fr)_110px_70px_120px_90px] min-w-[600px]"
              rows={filterRows(list, filter, (f) => [f.name, f.runtime])}
              rowKey={(f) => f.name}
              empty={
                list.length === 0
                  ? "There are no functions yet. Deploy one with the AWS CLI, SAM or an SDK."
                  : "No functions match this filter. Clear it to see them all."
              }
              columns={[
                { header: "Function", cell: (f) => <span className="font-mono text-sm">{f.name}</span> },
                { header: "Runtime", cell: (f) => <span className="text-muted">{f.runtime}</span> },
                { header: "Warm", cell: (f) => <span className="tabular-nums">{formatCount(f.warm)}</span> },
                { header: "Runs, last hour", cell: (f) => <span className="tabular-nums">{formatCount(f.runsLastHour)}</span> },
                { header: "Status", cell: (f) => (f.warm > 0 ? <Pill tone="good">Running</Pill> : <Pill tone="idle">Idle</Pill>) },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      <Panel label="Recent runs">
        <PanelHead>
          <PanelTitle>Recent runs</PanelTitle>
          <ListFilter label="Filter runs" value={runFilter} onChange={setRunFilter} />
        </PanelHead>
        <Loaded query={runs}>
          {(list) => (
            <DataTable
              label="Recent runs"
              grid="grid-cols-[96px_minmax(150px,1.4fr)_100px_80px_110px] min-w-[600px]"
              rows={filterRows(list, runFilter, (r) => [r.functionName, r.outcome])}
              rowKey={(r) => r.id}
              empty={
                list.length === 0
                  ? "No runs yet. Invoke a function and its runs appear here."
                  : "No runs match this filter. Clear it to see them all."
              }
              columns={[
                {
                  header: "Time",
                  cell: (r) => <span className="font-mono text-sm text-muted">{formatClock(r.startedAt, new Date())}</span>,
                },
                { header: "Function", cell: (r) => <span className="font-mono text-sm">{r.functionName}</span> },
                { header: "Duration", cell: (r) => <span className="tabular-nums">{`${formatCount(r.durationMs)} ms`}</span> },
                { header: "Start", cell: (r) => <span className="text-muted">{r.warmStart ? "Warm" : "Cold"}</span> },
                { header: "Result", cell: (r) => <Pill tone={outcomeTone[r.outcome]}>{r.outcome}</Pill> },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      <Note tone="info">
        <span>Memory limit is 512 MB per container, so heavy test runs can't exhaust this machine.</span>
      </Note>
    </>
  );
}
