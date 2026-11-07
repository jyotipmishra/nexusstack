import { useQuery } from "@tanstack/react-query";
import { useState, type ReactNode } from "react";
import type { ScreenProps } from "../App.tsx";
import type { S3Object } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import { StoredLink } from "../components/StoredLink.tsx";
import { Button, ChipGroup, CodeBlock, Kv, ListFilter, Loaded, Note, PageHead, Panel, PanelHead, PanelTitle } from "../components/ui.tsx";
import { useApi, useChange, useNotice } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatBytes, formatWhen } from "../lib/format.ts";
import { navigate } from "../routes.ts";

/**
 * What the user is looking at in one bucket. chosen is undefined until the user picks a
 * file, which shows the first one, and null after the chosen file is deleted.
 */
interface View {
  bucket: string;
  filter: string;
  chosen: string | null | undefined;
}

export function S3Screen({ param }: ScreenProps) {
  const api = useApi();
  const buckets = useQuery({ queryKey: ["s3", "buckets"], queryFn: () => api.resources.listBuckets() });
  const { run, pending } = useChange("s3");
  const [view, setView] = useState<View>({ bucket: "", filter: "", chosen: undefined });
  const bucket = param !== undefined && buckets.data?.includes(param) ? param : buckets.data?.[0];
  // Moving to another bucket starts afresh.
  const current: View = view.bucket === bucket ? view : { bucket: bucket ?? "", filter: "", chosen: undefined };
  const update = (change: Partial<View>) => setView({ ...current, ...change });

  return (
    <>
      <PageHead
        title="S3"
        subtitle="Browse buckets and inspect stored files."
        actions={
          <Button
            variant="primary"
            disabled={!bucket || pending}
            onClick={() =>
              void run(async () => {
                const object = await api.resources.uploadObject(current.bucket);
                setView({ bucket: current.bucket, filter: "", chosen: object.key });
                return `Added ${object.key} to ${current.bucket}. This is example data.`;
              })
            }
          >
            Upload file
          </Button>
        }
      />
      <Loaded query={buckets}>
        {(names) =>
          bucket === undefined ? (
            <p className="text-muted">There are no buckets yet. Create one with the AWS CLI or an SDK, and it appears here.</p>
          ) : (
            <>
              <ChipGroup label="Bucket" options={names} value={bucket} onChange={(b) => navigate("s3", b)} />
              <Bucket view={current} update={update} />
            </>
          )
        }
      </Loaded>
    </>
  );
}

function selectedKey(list: S3Object[], chosen: View["chosen"]): string | undefined {
  if (chosen === undefined) return list[0]?.key;
  return chosen ?? undefined;
}

function Bucket({ view, update }: { view: View; update: (change: Partial<View>) => void }) {
  const api = useApi();
  const { bucket, filter } = view;
  const objects = useQuery({ queryKey: ["s3", "objects", bucket], queryFn: () => api.resources.listObjects(bucket) });

  return (
    <div className="grid items-start gap-5 wide:grid-cols-[minmax(0,1fr)_minmax(0,340px)]">
      <Panel label={`Files in ${bucket}`}>
        <PanelHead>
          <ListFilter label="Filter by name" value={filter} onChange={(f) => update({ filter: f })} />
        </PanelHead>
        <Loaded query={objects}>
          {(list) => (
            <DataTable
              label={`Files in ${bucket}`}
              grid="grid-cols-[minmax(180px,2fr)_90px_150px] min-w-[460px]"
              rows={filterRows(list, filter, (o) => [o.key])}
              rowKey={(o) => o.key}
              selection={{ selected: selectedKey(list, view.chosen), onSelect: (o) => update({ chosen: o.key }) }}
              empty={
                list.length === 0
                  ? "This bucket is empty. Upload a file to add one."
                  : "No files match this filter. Clear it to see the whole bucket."
              }
              columns={[
                { header: "Name", cell: (o) => <span className="font-mono text-sm">{o.key}</span> },
                { header: "Size", cell: (o) => <span className="tabular-nums">{formatBytes(o.sizeBytes)}</span> },
                { header: "Last changed", cell: (o) => <span className="text-muted">{formatWhen(o.lastModified, new Date())}</span> },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      <Panel label="File details">
        <PanelHead>
          <PanelTitle>File details</PanelTitle>
        </PanelHead>
        <Loaded query={objects}>
          {(list) => {
            const key = selectedKey(list, view.chosen);
            const object = list.find((o) => o.key === key);
            return object ? (
              <FileDetails key={object.key} bucket={bucket} object={object} onDeleted={() => update({ chosen: null })} />
            ) : (
              <p className="p-4 text-muted">Select a file to see its details.</p>
            );
          }}
        </Loaded>
      </Panel>
    </div>
  );
}

function FileDetails({ bucket, object, onDeleted }: { bucket: string; object: S3Object; onDeleted: () => void }) {
  const api = useApi();
  const { show } = useNotice();
  const { run, pending } = useChange("s3");
  const [confirming, setConfirming] = useState(false);

  const entries: [string, ReactNode][] = [
    ["Type", object.contentType],
    ["Size", formatBytes(object.sizeBytes)],
    ["ETag", <span className="font-mono text-sm">{object.etag}</span>],
    ["Encryption", object.encryption],
  ];
  if (object.redirect !== undefined) entries.push(["Redirect", <StoredLink value={object.redirect} />]);

  return (
    <div className="flex flex-col gap-3 p-4">
      <p className="font-mono text-sm wrap-anywhere">{object.key}</p>
      <Kv entries={entries} />
      <CodeBlock label={`Contents of ${object.key}, as plain text`}>
        {object.previewText ?? "Binary file. Preview not available."}
      </CodeBlock>
      <p className="text-sm text-muted">Previews are plain text. The dashboard never runs HTML or scripts from stored files.</p>
      {confirming ? (
        <Note tone="warn">
          <div className="flex min-w-0 flex-1 flex-col gap-3">
            <p>
              Deleting <span className="font-mono text-sm wrap-anywhere">{object.key}</span> permanently removes it from{" "}
              <span className="font-mono text-sm">{bucket}</span>. It can't be undone unless you restore a snapshot.
            </p>
            <div className="flex flex-wrap gap-2">
              <Button className="min-h-[30px]" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
              <Button
                variant="danger"
                className="min-h-[30px]"
                disabled={pending}
                onClick={() =>
                  void run(async () => {
                    await api.resources.deleteObject(bucket, object.key);
                    onDeleted();
                    return `Deleted ${object.key}.`;
                  })
                }
              >
                Delete file
              </Button>
            </div>
          </div>
        </Note>
      ) : (
        <div className="flex flex-wrap gap-2">
          <Button
            onClick={() =>
              show({
                text: "This is example data, so nothing was downloaded. In the product, files save as attachments and never open in the dashboard.",
                tone: "info",
                screen: "s3",
              })
            }
          >
            Download
          </Button>
          <Button variant="danger" onClick={() => setConfirming(true)}>
            Delete file
          </Button>
        </div>
      )}
    </div>
  );
}
