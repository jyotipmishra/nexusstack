import { useQuery } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import type { ScreenProps } from "../App.tsx";
import type { Queue } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import {
  Button,
  ListFilter,
  Loaded,
  PageHead,
  Panel,
  PanelHead,
  PanelTitle,
  Pill,
  TextArea,
  TextInput,
  type Tone,
} from "../components/ui.tsx";
import { useApi, useChange } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { formatCount, formatWhen, plural } from "../lib/format.ts";
import { navigate, replaceLocation } from "../routes.ts";

function queueStatus(q: Queue): { tone: Tone; label: string } {
  if (q.deadLetter && q.waiting > 0) return { tone: "warn", label: "Failed items" };
  if (q.waiting > 0 || q.inFlight > 0) return { tone: "good", label: "Active" };
  return { tone: "idle", label: "Empty" };
}

export function SqsScreen({ param }: ScreenProps) {
  const api = useApi();
  const queues = useQuery({ queryKey: ["sqs", "queues"], queryFn: () => api.resources.listQueues() });
  const [filter, setFilter] = useState("");
  const list = queues.data ?? [];
  // Without a choice, open the queue that needs attention, as the design does.
  const queue = list.find((q) => q.name === param) ?? list.find((q) => queueStatus(q).tone === "warn") ?? list[0];

  return (
    <>
      <PageHead title="SQS" subtitle="Inspect queues, send test messages and clear them out." />
      <Panel label="Queues">
        <PanelHead>
          <PanelTitle>Queues</PanelTitle>
          <ListFilter label="Filter queues" value={filter} onChange={setFilter} />
        </PanelHead>
        <Loaded query={queues}>
          {(all) => (
            <DataTable
              label="Queues"
              grid="grid-cols-[minmax(170px,1.6fr)_90px_100px_90px_110px] min-w-[600px]"
              rows={filterRows(all, filter, (q) => [q.name])}
              rowKey={(q) => q.name}
              selection={{ selected: queue?.name, onSelect: (q) => navigate("sqs", q.name) }}
              empty={
                all.length === 0
                  ? "There are no queues yet. Create one with the AWS CLI or an SDK."
                  : "No queues match this filter. Clear it to see them all."
              }
              columns={[
                { header: "Queue", cell: (q) => <span className="font-mono text-sm">{q.name}</span> },
                { header: "Waiting", cell: (q) => <span className="tabular-nums">{formatCount(q.waiting)}</span> },
                { header: "In progress", cell: (q) => <span className="tabular-nums">{formatCount(q.inFlight)}</span> },
                { header: "Type", cell: (q) => <span className="text-muted">{q.type}</span> },
                {
                  header: "Status",
                  cell: (q) => {
                    const s = queueStatus(q);
                    return <Pill tone={s.tone}>{s.label}</Pill>;
                  },
                },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      {queue ? <QueueDetails key={queue.name} queue={queue} /> : null}
    </>
  );
}

function QueueDetails({ queue }: { queue: Queue }) {
  const api = useApi();
  const messages = useQuery({ queryKey: ["sqs", "messages", queue.name], queryFn: () => api.resources.listMessages(queue.name) });
  const { run, pending } = useChange("sqs");
  const [filter, setFilter] = useState("");
  const [body, setBody] = useState('{ "orderId": "o-1042", "action": "retry" }');
  const [confirm, setConfirm] = useState("");
  const name = <span className="font-mono">{queue.name}</span>;

  const send = (e: FormEvent) => {
    e.preventDefault();
    keepSelected();
    void run(async () => {
      await api.resources.sendMessage(queue.name, body);
      return `Sent 1 message to ${queue.name}.`;
    });
  };

  // Acting on a queue keeps it selected, even once it no longer needs attention.
  const keepSelected = () => replaceLocation("sqs", queue.name);

  const purge = () => {
    keepSelected();
    void run(async () => {
      const count = await api.resources.purgeQueue(queue.name);
      setConfirm("");
      return `Purged ${queue.name}, deleting ${plural(count, "message", "messages")}.`;
    });
  };

  return (
    <>
      <Panel label="Waiting messages">
        <PanelHead>
          <PanelTitle>Messages waiting in {name}</PanelTitle>
          <ListFilter label="Filter messages" value={filter} onChange={setFilter} />
        </PanelHead>
        <Loaded query={messages}>
          {(list) => (
            <DataTable
              label={`Messages waiting in ${queue.name}`}
              grid="grid-cols-[130px_80px_minmax(240px,1fr)] min-w-[500px]"
              rows={filterRows(list, filter, (m) => [m.body])}
              rowKey={(m) => m.id}
              empty={
                list.length === 0
                  ? "No messages are waiting. Send a test message below."
                  : "No messages match this filter. Clear it to see them all."
              }
              columns={[
                { header: "Sent", cell: (m) => <span className="text-muted">{formatWhen(m.sentAt, new Date())}</span> },
                { header: "Receives", cell: (m) => <span className="tabular-nums">{formatCount(m.receiveCount)}</span> },
                { header: "Body", cell: (m) => <span className="font-mono text-sm whitespace-pre-wrap">{m.body}</span> },
              ]}
            />
          )}
        </Loaded>
      </Panel>
      <div className="grid items-start gap-5 wide:grid-cols-2">
        <Panel label="Send a test message">
          <PanelHead>
            <PanelTitle>Send a test message to {name}</PanelTitle>
          </PanelHead>
          <form className="flex flex-col gap-3 p-4" onSubmit={send}>
            <TextArea label="Message body" value={body} onChange={setBody} />
            <div className="flex flex-wrap gap-2">
              <Button type="submit" variant="primary" disabled={body.trim() === "" || pending}>
                Send message
              </Button>
            </div>
          </form>
        </Panel>
        <Panel label="Purge">
          <PanelHead>
            <PanelTitle>Purge {name}</PanelTitle>
          </PanelHead>
          <div className="flex flex-col gap-3 p-4">
            <p>
              {queue.waiting === 0
                ? "There are no waiting messages, so there's nothing to purge."
                : `This permanently deletes all ${plural(queue.waiting, "waiting message", "waiting messages")}. It can't be undone unless you restore a snapshot.`}
            </p>
            <TextInput label="Type the queue name to confirm" value={confirm} onChange={setConfirm} />
            <div className="flex flex-wrap gap-2">
              <Button variant="danger" disabled={confirm !== queue.name || queue.waiting === 0 || pending} onClick={purge}>
                Purge messages
              </Button>
            </div>
          </div>
        </Panel>
      </div>
    </>
  );
}
