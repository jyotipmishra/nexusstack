import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { DataTable } from "../components/DataTable.tsx";
import { Button, ListFilter, Loaded, Note, PageHead, Panel, PanelHead, PanelTitle, TextInput } from "../components/ui.tsx";
import { useApi, useChange } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatBytes, formatWhen } from "../lib/format.ts";

export function SnapshotsScreen() {
  const api = useApi();
  const snapshots = useQuery({ queryKey: ["snapshots"], queryFn: () => api.resources.listSnapshots() });
  const { run, pending } = useChange("snapshots");
  const [filter, setFilter] = useState("");
  const [restoring, setRestoring] = useState<string | null>(null);

  return (
    <>
      <PageHead
        title="Snapshots"
        subtitle="Save this environment and return to it whenever you need."
        actions={
          <Button
            variant="primary"
            disabled={pending}
            onClick={() => void run(async () => `Saved snapshot ${(await api.resources.saveSnapshot()).name}.`)}
          >
            Save snapshot
          </Button>
        }
      />
      <Panel label="Snapshots">
        <PanelHead>
          <PanelTitle>Saved snapshots</PanelTitle>
          <ListFilter label="Filter snapshots" value={filter} onChange={setFilter} />
        </PanelHead>
        <Loaded query={snapshots}>
          {(list) => (
            <DataTable
              label="Saved snapshots"
              grid="grid-cols-[minmax(140px,1.4fr)_150px_80px_90px] min-w-[520px]"
              rows={filterRows(list, filter, (s) => [s.name])}
              rowKey={(s) => s.name}
              empty={
                list.length === 0
                  ? "No snapshots yet. Save one to come back to this state later."
                  : "No snapshots match this filter. Clear it to see them all."
              }
              columns={[
                { header: "Name", cell: (s) => <span className="font-mono text-sm">{s.name}</span> },
                { header: "Saved", cell: (s) => <span className="text-muted">{formatWhen(s.savedAt, new Date())}</span> },
                { header: "Size", cell: (s) => <span className="tabular-nums">{formatBytes(s.sizeBytes)}</span> },
                {
                  header: "Actions",
                  hideHeader: true,
                  cell: (s) => (
                    <Button aria-label={`Restore ${s.name}`} onClick={() => setRestoring(s.name)}>
                      Restore
                    </Button>
                  ),
                },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      {restoring === null ? null : (
        <RestoreConfirm
          key={restoring}
          name={restoring}
          pending={pending}
          onCancel={() => setRestoring(null)}
          onConfirm={() =>
            void run(async () => {
              await api.resources.restoreSnapshot(restoring);
              setRestoring(null);
              return `Restored ${restoring}. This is example data, so nothing changed.`;
            })
          }
        />
      )}
    </>
  );
}

function RestoreConfirm({
  name,
  pending,
  onCancel,
  onConfirm,
}: {
  name: string;
  pending: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const [typed, setTyped] = useState("");
  return (
    <section aria-label="Confirm restore">
      <Note tone="warn">
        <div className="flex min-w-0 flex-1 flex-col gap-3">
          <p>
            Restoring <span className="font-mono text-sm wrap-anywhere">{name}</span> replaces everything currently stored. Unsaved data
            will be lost.
          </p>
          <div className="max-w-80">
            <TextInput label="Type the snapshot name to confirm" value={typed} onChange={setTyped} />
          </div>
          <div className="flex flex-wrap gap-2">
            <Button className="min-h-[30px]" onClick={onCancel}>
              Cancel
            </Button>
            <Button variant="danger" className="min-h-[30px]" disabled={typed !== name || pending} onClick={onConfirm}>
              Restore and replace
            </Button>
          </div>
        </div>
      </Note>
    </section>
  );
}
