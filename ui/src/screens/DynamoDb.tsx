import { useQuery } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import type { ScreenProps } from "../App.tsx";
import type { Item, Table } from "../api/types.ts";
import { DataTable } from "../components/DataTable.tsx";
import { Button, ChipGroup, Kv, ListFilter, Loaded, PageHead, Panel, PanelHead, PanelTitle, TextInput } from "../components/ui.tsx";
import { useApi, useChange } from "../context.tsx";
import { filterRows } from "../lib/filter.ts";
import { plural } from "../lib/format.ts";
import { navigate } from "../routes.ts";

/** The key attributes of a table, partition key first. */
function keyAttributes(table: Table): string[] {
  return table.sortKey === undefined ? [table.partitionKey] : [table.partitionKey, table.sortKey];
}

function itemKey(table: Table, item: Item): string {
  return JSON.stringify(keyAttributes(table).map((k) => item[k]));
}

type Editor = { mode: "create" } | { mode: "edit"; item: Item };

export function DynamoDbScreen({ param }: ScreenProps) {
  const api = useApi();
  const tables = useQuery({ queryKey: ["dynamodb", "tables"], queryFn: () => api.resources.listTables() });
  const [editor, setEditor] = useState<{ table: string; editor: Editor } | null>(null);
  const table = tables.data?.find((t) => t.name === param) ?? tables.data?.[0];
  const open = editor?.table === table?.name ? editor?.editor : undefined;

  return (
    <>
      <PageHead
        title="DynamoDB"
        subtitle={
          table ? (
            <>
              Query and edit items in <span className="font-mono text-sm">{table.name}</span>.
            </>
          ) : (
            "Query and edit items."
          )
        }
        actions={
          <Button variant="primary" disabled={!table} onClick={() => setEditor({ table: table!.name, editor: { mode: "create" } })}>
            Add item
          </Button>
        }
      />
      <Loaded query={tables}>
        {(list) =>
          table ? (
            <>
              {list.length > 1 ? (
                <ChipGroup label="Table" options={list.map((t) => t.name)} value={table.name} onChange={(t) => navigate("dynamodb", t)} />
              ) : null}
              <TableView
                key={table.name}
                table={table}
                editor={open}
                onEdit={(item) => setEditor({ table: table.name, editor: { mode: "edit", item } })}
                onClose={() => setEditor(null)}
              />
            </>
          ) : (
            <p className="text-muted">There are no tables yet. Create one with the AWS CLI or an SDK, and it appears here.</p>
          )
        }
      </Loaded>
    </>
  );
}

function TableView({
  table,
  editor,
  onEdit,
  onClose,
}: {
  table: Table;
  editor: Editor | undefined;
  onEdit: (item: Item) => void;
  onClose: () => void;
}) {
  const api = useApi();
  const [draft, setDraft] = useState("");
  const [query, setQuery] = useState<string | undefined>(undefined);
  const [filter, setFilter] = useState("");
  const items = useQuery({
    queryKey: ["dynamodb", "items", table.name, query],
    queryFn: () => api.resources.queryItems(table.name, query),
  });

  const submitQuery = (e: FormEvent) => {
    e.preventDefault();
    setQuery(draft.trim() === "" ? undefined : draft.trim());
  };

  return (
    <div className="grid items-start gap-5 wide:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
      <Panel label="Items">
        <PanelHead>
          <PanelTitle>Items</PanelTitle>
          <span className="text-sm text-muted tabular-nums">
            {items.data ? `${plural(items.data.length, "item", "items")} · ` : ""}partition key{" "}
            <span className="font-mono">{table.partitionKey}</span>
          </span>
        </PanelHead>
        <div className="flex flex-wrap items-end gap-3 border-b border-line px-4 py-3">
          <form onSubmit={submitQuery} className="flex flex-[1_1_260px] flex-wrap items-end gap-2" aria-label="Query items">
            <div className="min-w-0 flex-[1_1_160px]">
              <TextInput label={`Query by ${table.partitionKey}`} value={draft} onChange={setDraft} />
            </div>
            <Button type="submit">Run query</Button>
            {query === undefined ? null : (
              <Button
                onClick={() => {
                  setDraft("");
                  setQuery(undefined);
                }}
              >
                Show all
              </Button>
            )}
          </form>
          <ListFilter label="Filter" value={filter} onChange={setFilter} />
        </div>
        <Loaded query={items}>
          {(list) => (
            <DataTable
              label={`Items in ${table.name}`}
              grid="grid-cols-[minmax(120px,1fr)_minmax(120px,1fr)_minmax(110px,1fr)_minmax(80px,0.7fr)] min-w-[520px]"
              rows={filterRows(list, filter, (item) => Object.values(item))}
              rowKey={(item) => itemKey(table, item)}
              selection={{ selected: editor?.mode === "edit" ? itemKey(table, editor.item) : undefined, onSelect: onEdit }}
              empty={
                query !== undefined && list.length === 0
                  ? `No items have ${table.partitionKey} = ${query}. Check the value, or show all items.`
                  : list.length === 0
                    ? "This table is empty. Add an item to get started."
                    : "No items match this filter. Clear it to see every item."
              }
              columns={table.columns.map((column) => ({
                header: column,
                cell: (item: Item) => (
                  <span className={keyAttributes(table).includes(column) ? "font-mono text-sm" : ""}>{item[column] ?? ""}</span>
                ),
              }))}
            />
          )}
        </Loaded>
      </Panel>
      <div className="flex min-w-0 flex-col gap-5">
        <Panel label="Table">
          <PanelHead>
            <PanelTitle>Table</PanelTitle>
          </PanelHead>
          <div className="p-4">
            <Kv
              entries={[
                ["Sort key", table.sortKey === undefined ? "None" : <span className="font-mono text-sm">{table.sortKey}</span>],
                ["Indexes", table.indexes.length === 0 ? "None" : <span className="font-mono text-sm">{table.indexes.join(", ")}</span>],
                [
                  "Streams",
                  table.streamTarget === undefined ? (
                    "Off"
                  ) : (
                    <>
                      On, sends to <span className="font-mono text-sm">{table.streamTarget}</span>
                    </>
                  ),
                ],
                ["Item expiry", table.expiry ? "On" : "Off"],
              ]}
            />
          </div>
        </Panel>
        {editor ? (
          <ItemEditor key={editor.mode === "edit" ? itemKey(table, editor.item) : "new"} table={table} editor={editor} onClose={onClose} />
        ) : null}
      </div>
    </div>
  );
}

function ItemEditor({ table, editor, onClose }: { table: Table; editor: Editor; onClose: () => void }) {
  const api = useApi();
  const { run, pending } = useChange("dynamodb");
  const keys = keyAttributes(table);
  const [values, setValues] = useState<Item>(() =>
    editor.mode === "edit" ? { ...editor.item } : Object.fromEntries(table.columns.map((c) => [c, ""])),
  );
  const missing = keys.filter((k) => !values[k]?.trim());

  const save = async (e: FormEvent) => {
    e.preventDefault();
    const item = Object.fromEntries(Object.entries(values).map(([k, v]) => [k, keys.includes(k) ? v.trim() : v]));
    const label = keys.map((k) => item[k]).join(" / ");
    const saved = await run(async () => {
      if (editor.mode === "create") {
        await api.resources.createItem(table.name, item);
        return `Added item ${label} to ${table.name}.`;
      }
      await api.resources.updateItem(table.name, item);
      return `Saved item ${label}.`;
    });
    if (saved) onClose();
  };

  return (
    <Panel label={editor.mode === "create" ? "New item" : "Edit item"}>
      <PanelHead>
        <PanelTitle>{editor.mode === "create" ? "New item" : "Edit item"}</PanelTitle>
      </PanelHead>
      <form className="flex flex-col gap-3 p-4" onSubmit={(e) => void save(e)}>
        {table.columns.map((column) => (
          <TextInput
            key={column}
            label={keys.includes(column) ? `${column} (key)` : column}
            value={values[column] ?? ""}
            readOnly={editor.mode === "edit" && keys.includes(column)}
            onChange={(v) => setValues({ ...values, [column]: v })}
          />
        ))}
        {missing.length > 0 ? <p className="text-sm text-muted">{`Fill in ${missing.join(" and ")} to save.`}</p> : null}
        <div className="flex flex-wrap gap-2">
          <Button type="submit" variant="primary" disabled={missing.length > 0 || pending}>
            {editor.mode === "create" ? "Add item" : "Save changes"}
          </Button>
          <Button onClick={onClose}>Cancel</Button>
        </div>
      </form>
    </Panel>
  );
}
