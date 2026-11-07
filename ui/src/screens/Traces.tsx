import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import type { Span } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import { ListFilter, Loaded, PageHead, Panel, PanelHead } from "../components/ui.tsx";
import { useApi } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { plural } from "../lib/format.ts";

// Indentation shows which call made which. Classes are listed in full so Tailwind finds them.
const indent = ["pl-0", "pl-3", "pl-6", "pl-9"];

function Bar({ span, total }: { span: Span; total: number }) {
  const left = (span.startMs / total) * 100;
  const width = Math.max((span.durationMs / total) * 100, 0.8);
  // SVG attributes position the bar, because inline styles would break the CSP.
  return (
    <svg viewBox="0 0 100 16" preserveAspectRatio="none" aria-hidden="true" className="block h-4 w-full rounded-[3px] bg-bg">
      <rect x={left} y={2} width={width} height={12} className={span.depth === 1 ? "fill-bar-alt" : "fill-bar"} />
    </svg>
  );
}

export function TracesScreen() {
  const api = useApi();
  const trace = useQuery({ queryKey: ["trace"], queryFn: () => api.resources.getLatestTrace() });
  const [filter, setFilter] = useState("");

  return (
    <>
      <PageHead title="Traces" subtitle="Follow one request across every service it touched." />
      <Loaded query={trace}>
        {(t) => (
          <Panel label={`Trace of ${t.name}`}>
            <PanelHead>
              <h2 className="font-mono text-lg font-semibold">{t.name}</h2>
              <span className="text-sm text-muted tabular-nums">{`${t.durationMs} ms · ${plural(t.spans.length, "step", "steps")}`}</span>
              <ListFilter label="Filter by service" value={filter} onChange={setFilter} />
            </PanelHead>
            <DataTable
              label={`Steps in ${t.name}`}
              grid="grid-cols-[minmax(130px,210px)_minmax(0,1fr)_70px] min-w-[520px]"
              rows={filterRows(t.spans, filter, (s) => [s.service, s.operation])}
              rowKey={(s) => s.id}
              empty="No steps match this filter. Clear it to see the whole request."
              columns={[
                {
                  header: "Step",
                  cell: (s) => (
                    <span className={`block ${indent[Math.min(s.depth, indent.length - 1)]}`}>
                      <span className="font-medium">{s.service}</span> <span className="font-mono text-sm text-muted">{s.operation}</span>
                    </span>
                  ),
                },
                {
                  header: "Timeline",
                  cell: (s) => (
                    <>
                      <span className="sr-only">{`Starts at ${s.startMs} ms`}</span>
                      <Bar span={s} total={t.durationMs} />
                    </>
                  ),
                },
                {
                  header: "Duration",
                  cell: (s) => <span className="block text-right text-muted tabular-nums">{`${s.durationMs} ms`}</span>,
                },
              ]}
            />
          </Panel>
        )}
      </Loaded>
    </>
  );
}
