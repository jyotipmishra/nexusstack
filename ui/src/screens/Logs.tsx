import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import type { LogLevel } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import { ChipGroup, Loaded, PageHead, Panel, Pill, type Tone } from "../components/ui.tsx";
import { useApi } from "../context.tsx";
import { formatClock } from "../lib/format.ts";

const levels = ["All", "Info", "Warn", "Error"] as const;
const levelTone: Record<LogLevel, Tone> = { Info: "idle", Warn: "warn", Error: "crit" };

export function LogsScreen() {
  const api = useApi();
  const logs = useQuery({ queryKey: ["logs"], queryFn: () => api.resources.listLogs() });
  const [level, setLevel] = useState<(typeof levels)[number]>("All");
  const [service, setService] = useState("All");

  return (
    <>
      <PageHead title="Logs" subtitle="Credentials and tokens are removed before logs are stored." />
      <Loaded query={logs}>
        {(list) => {
          const services = ["All", ...new Set(list.map((l) => l.service))];
          const visible = list.filter((l) => (level === "All" || l.level === level) && (service === "All" || l.service === service));
          return (
            <>
              <div className="flex flex-col gap-2">
                <ChipGroup label="Level" options={levels} value={level} onChange={setLevel} showLabel />
                <ChipGroup label="Service" options={services} value={service} onChange={setService} showLabel />
              </div>
              <Panel label="Log entries">
                <DataTable
                  label="Log entries"
                  grid="grid-cols-[96px_76px_110px_minmax(240px,1fr)] min-w-[640px]"
                  rows={visible}
                  rowKey={(l) => l.id}
                  empty={
                    list.length === 0
                      ? "No logs yet. Calls to any service appear here."
                      : "No logs match these filters. Choose All to see everything."
                  }
                  columns={[
                    { header: "Time", cell: (l) => <span className="font-mono text-sm text-muted">{formatClock(l.at, new Date())}</span> },
                    { header: "Level", cell: (l) => <Pill tone={levelTone[l.level]}>{l.level}</Pill> },
                    { header: "Service", cell: (l) => l.service },
                    { header: "Message", cell: (l) => <span className="font-mono text-sm">{l.message}</span> },
                  ]}
                />
              </Panel>
            </>
          );
        }}
      </Loaded>
    </>
  );
}
