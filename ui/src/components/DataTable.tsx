import type { ReactNode } from "react";

export interface Column<T> {
  header: string;
  cell: (row: T) => ReactNode;
  /** Keeps the header for screen readers only, such as for a column of buttons. */
  hideHeader?: boolean;
}

interface Props<T> {
  label: string;
  columns: Column<T>[];
  /** Tailwind classes setting grid-template-columns and a minimum width. */
  grid: string;
  rows: T[];
  rowKey: (row: T) => string;
  empty: ReactNode;
  /** Makes each row a button that selects it. */
  selection?: { selected: string | undefined; onSelect: (row: T) => void };
}

const rowClass = "grid w-full items-center gap-3 border-b border-line px-4 py-[7px] text-left last:border-b-0 *:min-w-0 *:wrap-anywhere";
const headClass = `${rowClass} min-h-[34px] bg-bg text-xs font-semibold text-muted`;

function HeaderCells<T>({ columns, role }: { columns: Column<T>[]; role?: "columnheader" }) {
  return columns.map((c) => (
    <span key={c.header} role={role} className={c.hideHeader ? "sr-only" : undefined}>
      {c.header}
    </span>
  ));
}

/**
 * A list laid out on a CSS grid, so columns line up and wide lists scroll inside their own
 * panel. Cells render text through React, so stored data can't become markup.
 */
export function DataTable<T>({ label, columns, grid, rows, rowKey, empty, selection }: Props<T>) {
  const emptyState = rows.length === 0 ? <p className="p-4 text-muted">{empty}</p> : null;

  if (selection) {
    return (
      <div className="relative overflow-x-auto">
        <div aria-hidden="true" className={`${headClass} ${grid}`}>
          <HeaderCells columns={columns} />
        </div>
        <ul aria-label={label} className="m-0 list-none p-0">
          {rows.map((row) => {
            const key = rowKey(row);
            const on = key === selection.selected;
            return (
              <li key={key} className={`border-b border-line last:border-b-0 ${grid}`}>
                <button
                  type="button"
                  aria-pressed={on}
                  onClick={() => selection.onSelect(row)}
                  className={`${rowClass} min-h-[42px] border-b-0 hover:bg-raised ${on ? "bg-accent-soft shadow-[inset_3px_0_0_var(--accent)] hover:bg-accent-soft" : ""} ${grid}`}
                >
                  {columns.map((c, i) => (
                    <span key={c.header}>
                      {i > 0 ? <span className="sr-only">{`, ${c.header}:`}</span> : null}
                      {i > 0 ? " " : null}
                      {c.cell(row)}
                    </span>
                  ))}
                </button>
              </li>
            );
          })}
        </ul>
        {emptyState}
      </div>
    );
  }

  return (
    <div role="group" aria-label={label} tabIndex={0} className="relative overflow-x-auto">
      <div role="table" aria-label={label}>
        <div role="rowgroup">
          <div role="row" className={`${headClass} ${grid}`}>
            <HeaderCells columns={columns} role="columnheader" />
          </div>
        </div>
        <div role="rowgroup">
          {rows.map((row) => (
            <div role="row" key={rowKey(row)} className={`${rowClass} min-h-[42px] ${grid}`}>
              {columns.map((c) => (
                <span role="cell" key={c.header}>
                  {c.cell(row)}
                </span>
              ))}
            </div>
          ))}
        </div>
      </div>
      {emptyState}
    </div>
  );
}
