import * as ToggleGroup from "@radix-ui/react-toggle-group";
import type { UseQueryResult } from "@tanstack/react-query";
import { useEffect, useId, useRef, type ButtonHTMLAttributes, type ReactNode } from "react";
import { ApiError, type DataSource } from "../api/types.ts";
import { consumeFocusRequest } from "../routes.ts";

export function Icon({ d, size }: { d: string; size: number }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.9"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      className="flex-none"
    >
      <path d={d} />
    </svg>
  );
}

export const icons = {
  info: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 11v5M12 8h.01",
  warn: "M12 4l9 16H3zM12 10v4M12 17h.01",
  search: "M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM20 20l-3.5-3.5",
  sun: "M12 16a4 4 0 1 0 0-8 4 4 0 0 0 0 8zM12 3v2M12 19v2M3 12h2M19 12h2M5.6 5.6l1.4 1.4M17 17l1.4 1.4M5.6 18.4L7 17M17 7l1.4-1.4",
  moon: "M20 14.5A8 8 0 0 1 9.5 4a8 8 0 1 0 10.5 10.5z",
};

const buttonVariants = {
  default: "border-line bg-panel hover:bg-raised",
  primary: "border-accent bg-accent text-on-accent hover:brightness-110",
  danger: "border-crit bg-panel text-crit hover:bg-crit-soft",
};

export function Button({
  variant = "default",
  className = "",
  ...props
}: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: keyof typeof buttonVariants }) {
  return (
    <button
      type="button"
      className={`inline-flex min-h-9 items-center justify-center gap-1.5 rounded-control border px-3 font-medium disabled:cursor-not-allowed disabled:opacity-50 ${buttonVariants[variant]} ${className}`}
      {...props}
    />
  );
}

export function Panel({ label, children, className = "" }: { label?: string; children: ReactNode; className?: string }) {
  return (
    <section aria-label={label} className={`min-w-0 rounded-panel border border-line bg-panel ${className}`}>
      {children}
    </section>
  );
}

export function PanelHead({ children }: { children: ReactNode }) {
  return <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">{children}</div>;
}

export function PanelTitle({ children }: { children: ReactNode }) {
  return <h2 className="text-lg font-semibold">{children}</h2>;
}

export type Tone = "good" | "warn" | "crit" | "idle";

// Status always pairs a shape with a word, so it never depends on color alone.
const pillTones: Record<Tone, string> = {
  good: "bg-good-soft text-good before:rounded-full before:bg-current",
  warn: "bg-warn-soft text-warn before:rotate-45 before:bg-current",
  crit: "bg-crit-soft text-crit before:bg-current",
  idle: "bg-raised text-muted before:rounded-full before:border-[1.5px] before:border-current",
};

export function Pill({ tone, children }: { tone: Tone; children: ReactNode }) {
  return (
    <span
      className={`inline-flex w-fit items-center gap-[5px] whitespace-nowrap rounded-pill py-px pr-2 pl-1.5 text-xs font-medium before:size-[7px] before:flex-none before:content-[''] ${pillTones[tone]}`}
    >
      {children}
    </span>
  );
}

export function Tag({ children }: { children: ReactNode }) {
  return <span className="inline-block w-fit rounded-tag bg-raised px-1.5 text-tag text-muted">{children}</span>;
}

export function SourceTag({ source }: { source: DataSource }) {
  return source === "live" ? <Pill tone="good">Live from the admin API</Pill> : <Tag>Example data</Tag>;
}

export function Note({
  tone,
  children,
  role,
}: {
  tone: "info" | "warn" | "crit";
  children: ReactNode;
  role?: "status" | "alert" | "note";
}) {
  const toneClass = { info: "bg-accent-soft", warn: "bg-warn-soft", crit: "bg-crit-soft" }[tone];
  return (
    <div role={role} className={`flex flex-wrap items-start gap-2.5 rounded-control px-3 py-2.5 text-md text-fg ${toneClass}`}>
      <span className="mt-0.5">
        <Icon d={tone === "info" ? icons.info : icons.warn} size={15} />
      </span>
      {children}
    </div>
  );
}

export function Kv({ entries }: { entries: [string, ReactNode][] }) {
  return (
    <dl className="m-0 grid grid-cols-[minmax(96px,max-content)_minmax(0,1fr)] gap-x-2.5 gap-y-1.5 text-md">
      {entries.map(([term, value]) => (
        <div key={term} className="contents">
          <dt className="text-muted">{term}</dt>
          <dd className="m-0 wrap-anywhere">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

/** Stored text, shown exactly as stored and never interpreted. */
export function CodeBlock({ children, label }: { children: string; label: string }) {
  return (
    <pre
      aria-label={label}
      tabIndex={0}
      className="m-0 max-h-80 overflow-auto rounded-control border border-line bg-bg px-3 py-2.5 font-mono text-sm whitespace-pre-wrap wrap-anywhere"
    >
      {children}
    </pre>
  );
}

const inputClass = "min-h-9 w-full rounded-control border border-line-strong bg-bg px-2.5 py-1.5 font-normal text-fg";

/** A one-line field for names, keys and values, so it uses the monospace font. */
export function TextInput({
  label,
  value,
  onChange,
  readOnly,
}: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  readOnly?: boolean;
}) {
  const id = useId();
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor={id} className="text-md font-medium">
        {label}
      </label>
      <input
        id={id}
        className={`${inputClass} font-mono text-sm read-only:bg-raised`}
        value={value}
        readOnly={readOnly}
        autoComplete="off"
        spellCheck={false}
        onChange={(e) => onChange(e.target.value)}
      />
    </div>
  );
}

export function TextArea({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  const id = useId();
  return (
    <div className="flex flex-col gap-1">
      <label htmlFor={id} className="text-md font-medium">
        {label}
      </label>
      <textarea
        id={id}
        className={`${inputClass} min-h-[84px] resize-y font-mono text-sm`}
        value={value}
        spellCheck={false}
        onChange={(e) => onChange(e.target.value)}
      />
    </div>
  );
}

/** A filter box for a list, shown in the list's panel heading. */
export function ListFilter({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  const id = useId();
  return (
    <div className="flex min-w-0 flex-[1_1_220px] items-center gap-2 wide:max-w-80">
      <label htmlFor={id} className="whitespace-nowrap text-md text-muted">
        {label}
      </label>
      <input
        id={id}
        type="search"
        className={inputClass}
        value={value}
        autoComplete="off"
        spellCheck={false}
        onChange={(e) => onChange(e.target.value)}
      />
    </div>
  );
}

/** A row of choices where exactly one is selected, with arrow-key navigation. */
export function ChipGroup<T extends string>({
  label,
  options,
  value,
  onChange,
  showLabel,
}: {
  label: string;
  options: readonly T[];
  value: T;
  onChange: (value: T) => void;
  showLabel?: boolean;
}) {
  const id = useId();
  return (
    <ToggleGroup.Root
      type="single"
      aria-labelledby={id}
      value={value}
      onValueChange={(next) => {
        // Radix reports "" when the selected chip is pressed again. Keep the selection.
        if (next) onChange(next as T);
      }}
      className="flex flex-wrap items-center gap-1.5"
    >
      <span id={id} className={showLabel ? "w-16 text-md text-muted" : "sr-only"}>
        {label}
      </span>
      {options.map((option) => (
        <ToggleGroup.Item
          key={option}
          value={option}
          className="min-h-8 rounded-chip border border-line bg-panel px-[11px] text-md hover:bg-raised data-[state=on]:border-accent data-[state=on]:bg-accent-soft data-[state=on]:font-semibold data-[state=on]:text-accent-fg"
        >
          {option}
        </ToggleGroup.Item>
      ))}
    </ToggleGroup.Root>
  );
}

export function PageHead({
  title,
  subtitle,
  actions,
  sourceNote,
  liveNote,
}: {
  title: string;
  subtitle: ReactNode;
  actions?: ReactNode;
  /** Replaces the default note under the title about example data. */
  sourceNote?: ReactNode;
  /** In a live build: what the page can and can't show. Replaces the example-data note. */
  liveNote?: ReactNode;
}) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    // After the user moves to another screen, start there, as a page load would.
    if (consumeFocusRequest()) heading.current?.focus();
  }, []);
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex min-w-0 flex-[1_1_260px] flex-col gap-[3px]">
          <h1 ref={heading} tabIndex={-1} className="text-2xl leading-tight font-semibold text-balance">
            {title}
          </h1>
          <p className="text-muted">{subtitle}</p>
        </div>
        {actions ? <div className="flex flex-wrap gap-2">{actions}</div> : null}
      </div>
      {liveNote === undefined ? (
        <p className="flex flex-wrap items-center gap-2 text-sm text-muted">
          <Tag>Example data</Tag>
          {sourceNote ?? "Not from your instance. The server doesn't provide this yet, and changes last until you reload."}
        </p>
      ) : (
        <p className="text-sm text-muted">{liveNote}</p>
      )}
    </div>
  );
}

/** Data the server doesn't provide yet. Shown in a live build instead of example data. */
export function NotAvailable({ message, title = "Not available yet." }: { message: string; title?: string }) {
  return (
    <Note tone="info">
      <span className="min-w-0 flex-1">
        <b className="font-semibold">{title}</b> {message}
      </span>
    </Note>
  );
}

export function errorMessage(error: unknown): string {
  return error instanceof ApiError ? error.message : "Something went wrong. Try again.";
}

/**
 * Shows loading and error states, then the content once the data has arrived. Data the
 * server doesn't provide yet shows as "Not available yet", with no retry.
 */
export function Loaded<T>({
  query,
  children,
  inPanel,
}: {
  query: UseQueryResult<T>;
  children: (data: T) => ReactNode;
  /** Pads the "not available" state to sit inside a panel. */
  inPanel?: boolean;
}) {
  if (query.isPending) {
    return (
      <p role="status" className="p-4 text-muted">
        Loading…
      </p>
    );
  }
  if (query.isError && query.error instanceof ApiError && query.error.reason === "unavailable") {
    return (
      <div className={inPanel ? "p-4" : undefined}>
        <NotAvailable message={query.error.message} />
      </div>
    );
  }
  if (query.isError) {
    return (
      <div className="p-4">
        <Note tone="crit" role="alert">
          <span className="flex-1">{errorMessage(query.error)}</span>
          <Button className="min-h-[30px]" onClick={() => void query.refetch()}>
            Try again
          </Button>
        </Note>
      </div>
    );
  }
  return <>{children(query.data)}</>;
}
