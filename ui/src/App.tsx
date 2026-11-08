import * as ToggleGroup from "@radix-ui/react-toggle-group";
import { QueryClientProvider, useQuery, type QueryClient } from "@tanstack/react-query";
import { useRef, useState, type ComponentType } from "react";
import type { DashboardApi, Resource, ResourceKind, ScreenId } from "./api/types.ts";
import { Button, Icon, icons, Loaded, Note, Panel, PanelHead, PanelTitle, Tag } from "./components/ui.tsx";
import { ApiProvider, NoticeProvider, useApi, useNotice } from "./context.tsx";
import { plural } from "./lib/format.ts";
import { useTheme, type Theme } from "./lib/theme.ts";
import { groups, hrefFor, requestFocusFor, routes, useLocation } from "./routes.ts";
import { useServiceBuilt } from "./services.ts";
import { DynamoDbScreen } from "./screens/DynamoDb.tsx";
import { LambdaScreen } from "./screens/Lambda.tsx";
import { LogsScreen } from "./screens/Logs.tsx";
import { OverviewScreen } from "./screens/Overview.tsx";
import { S3Screen } from "./screens/S3.tsx";
import { SecurityScreen } from "./screens/Security.tsx";
import { SnapshotsScreen } from "./screens/Snapshots.tsx";
import { SqsScreen } from "./screens/Sqs.tsx";
import { TracesScreen } from "./screens/Traces.tsx";
import { UnavailableScreen } from "./screens/Unavailable.tsx";

export interface ScreenProps {
  param: string | undefined;
}

const screens: Record<ScreenId, ComponentType<ScreenProps>> = {
  overview: OverviewScreen,
  s3: S3Screen,
  dynamodb: DynamoDbScreen,
  sqs: SqsScreen,
  lambda: LambdaScreen,
  traces: TracesScreen,
  logs: LogsScreen,
  snapshots: SnapshotsScreen,
  security: SecurityScreen,
};

const kinds: Record<ResourceKind, { label: string; screen: ScreenId; selects: boolean; one: string; many: string }> = {
  bucket: { label: "S3 bucket", screen: "s3", selects: true, one: "bucket", many: "buckets" },
  table: { label: "DynamoDB table", screen: "dynamodb", selects: true, one: "table", many: "tables" },
  queue: { label: "SQS queue", screen: "sqs", selects: true, one: "queue", many: "queues" },
  function: { label: "Lambda function", screen: "lambda", selects: false, one: "function", many: "functions" },
};

export function App({ api, client }: { api: DashboardApi; client: QueryClient }) {
  return (
    <ApiProvider api={api}>
      <QueryClientProvider client={client}>
        <NoticeProvider>
          <Shell />
        </NoticeProvider>
      </QueryClientProvider>
    </ApiProvider>
  );
}

function Shell() {
  const location = useLocation();
  const [query, setQuery] = useState("");
  const main = useRef<HTMLElement>(null);
  const Screen = screens[location.screen];
  // A live build shows no example data, so screens the server can't fill yet say so instead.
  const live = useApi().resources.source === "unavailable";

  return (
    <div className="flex min-h-dvh flex-col wide:flex-row">
      <button
        type="button"
        className="sr-only rounded-control border border-accent bg-panel px-3 py-2 font-medium focus:not-sr-only focus:fixed focus:top-2 focus:left-2 focus:z-10"
        onClick={() => main.current?.focus()}
      >
        Skip to content
      </button>
      <Sidebar current={location.screen} onNavigate={() => setQuery("")} />
      <div className="flex min-w-0 flex-1 flex-col">
        <TopBar query={query} onQuery={setQuery} />
        <main ref={main} tabIndex={-1} className="flex flex-col gap-5 p-4 focus:outline-none wide:p-6">
          {query.trim() ? <SearchResults query={query} onClear={() => setQuery("")} /> : null}
          <ScreenNotice screen={location.screen} />
          {live && location.screen !== "overview" ? (
            <UnavailableScreen key={location.screen} screen={location.screen} />
          ) : (
            <Screen key={location.screen} param={location.param} />
          )}
        </main>
      </div>
    </div>
  );
}

function useResources() {
  const api = useApi();
  return useQuery({ queryKey: ["resources"], queryFn: () => api.resources.listResources() });
}

function Sidebar({ current, onNavigate }: { current: ScreenId; onNavigate: () => void }) {
  const resources = useResources();
  const count = (kind: ResourceKind) => resources.data?.filter((r) => r.kind === kind).length;
  const built = useServiceBuilt();

  return (
    <nav
      aria-label="Main"
      className="flex flex-col gap-[18px] border-b border-line bg-panel px-3 py-4 max-wide:gap-3 wide:w-56 wide:flex-none wide:border-r wide:border-b-0"
    >
      <div className="flex items-center gap-2.5 px-2 py-1 text-lg font-semibold">
        <span aria-hidden="true" className="grid size-[26px] place-items-center rounded-control bg-accent text-on-accent">
          <svg
            width="16"
            height="16"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2.4"
            strokeLinecap="round"
            strokeLinejoin="round"
          >
            <path d="M5 19V5l14 14V5" />
          </svg>
        </span>
        NexusStack
      </div>
      <div className="flex flex-col gap-[18px] max-wide:flex-row max-wide:flex-wrap max-wide:gap-1.5">
        {groups.map((group) => (
          <div key={group} className="flex flex-col gap-0.5 max-wide:contents">
            <div className="px-2 pb-1 text-2xs font-semibold tracking-[.06em] text-muted uppercase max-wide:sr-only">{group}</div>
            {routes
              .filter((r) => r.group === group)
              .map((r) => {
                const on = r.id === current;
                const n = r.counts ? count(r.counts) : undefined;
                const notBuilt = r.service !== undefined && built(r.service) === false;
                return (
                  <a
                    key={r.id}
                    href={hrefFor(r.id)}
                    aria-current={on ? "page" : undefined}
                    onClick={() => {
                      requestFocusFor(r.id);
                      onNavigate();
                    }}
                    className={`flex min-h-9 items-center gap-2.5 rounded-control px-2 py-1.5 no-underline max-wide:border max-wide:border-line max-wide:px-2.5 ${on ? "bg-accent-soft font-semibold text-accent-fg max-wide:border-accent" : "text-fg hover:bg-raised"}`}
                  >
                    <Icon d={r.icon} size={16} />
                    {r.label}
                    {notBuilt ? (
                      <span className="ml-auto pl-1 text-xs font-normal text-muted">
                        <span aria-hidden="true">Not built</span>
                        <span className="sr-only">, not built yet</span>
                      </span>
                    ) : n === undefined ? null : (
                      <span className="ml-auto pl-1 text-xs font-normal text-muted tabular-nums">
                        <span aria-hidden="true">{n}</span>
                        <span className="sr-only">{`, ${plural(n, kinds[r.counts!].one, kinds[r.counts!].many)}`}</span>
                      </span>
                    )}
                  </a>
                );
              })}
          </div>
        ))}
      </div>
    </nav>
  );
}

function TopBar({ query, onQuery }: { query: string; onQuery: (q: string) => void }) {
  const api = useApi();
  const account = useQuery({ queryKey: ["account"], queryFn: () => api.resources.getAccount() });
  const { theme, choose } = useTheme();

  return (
    <header className="flex flex-wrap items-center gap-2.5 border-b border-line bg-panel px-4 py-2.5 wide:px-6">
      <label className="flex min-h-[38px] min-w-0 flex-[1_1_220px] cursor-text items-center gap-2 rounded-control border border-line-strong bg-bg px-2.5 text-muted">
        <Icon d={icons.search} size={15} />
        <span className="sr-only">Search resources</span>
        <input
          type="search"
          value={query}
          onChange={(e) => onQuery(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Escape") onQuery("");
          }}
          placeholder="Find a bucket, table, queue or function"
          autoComplete="off"
          spellCheck={false}
          className="min-w-0 flex-1 border-0 bg-transparent text-fg focus-visible:outline-none"
        />
      </label>
      <div className="flex items-center gap-1.5 text-md text-muted">
        {api.resources.source === "example" ? <Tag>Example data</Tag> : null}
        {account.data ? (
          <>
            <span className="font-mono text-sm">{account.data.region}</span>
            <span aria-hidden="true">·</span>
            <span className="font-mono text-sm">{account.data.account}</span>
          </>
        ) : account.isError ? (
          <span>Region and account not available yet</span>
        ) : null}
      </div>
      <ToggleGroup.Root
        type="single"
        aria-label="Theme"
        value={theme}
        onValueChange={(next) => {
          if (next) choose(next as Theme);
        }}
        className="inline-flex gap-0.5 rounded-group bg-raised p-0.5"
      >
        {(["light", "dark"] as const).map((t) => (
          <ToggleGroup.Item
            key={t}
            value={t}
            className="flex min-h-[34px] items-center gap-1.5 rounded-[6px] px-2.5 text-md text-muted data-[state=on]:bg-panel data-[state=on]:font-semibold data-[state=on]:text-fg data-[state=on]:shadow-[0_0_0_1px_var(--line)]"
          >
            <Icon d={t === "light" ? icons.sun : icons.moon} size={14} />
            {t === "light" ? "Light" : "Dark"}
          </ToggleGroup.Item>
        ))}
      </ToggleGroup.Root>
    </header>
  );
}

function SearchResults({ query, onClear }: { query: string; onClear: () => void }) {
  const resources = useResources();
  const needle = query.trim().toLowerCase();

  const href = (r: Resource) => {
    const kind = kinds[r.kind];
    return hrefFor(kind.screen, kind.selects ? r.name : undefined);
  };

  return (
    <Panel label="Search results">
      <PanelHead>
        <PanelTitle>{`Results for “${query.trim()}”`}</PanelTitle>
        <Button onClick={onClear}>Clear</Button>
      </PanelHead>
      <Loaded query={resources} inPanel>
        {(all) => {
          const hits = all.filter((r) => r.name.toLowerCase().includes(needle));
          return hits.length === 0 ? (
            <p className="p-4 text-muted">Nothing matches. Check the spelling, or try part of the name.</p>
          ) : (
            <ul className="m-0 list-none p-0">
              {hits.map((r) => (
                <li key={`${r.kind}:${r.name}`} className="border-b border-line last:border-b-0">
                  <a
                    href={href(r)}
                    onClick={() => {
                      requestFocusFor(kinds[r.kind].screen);
                      onClear();
                    }}
                    className="grid min-h-[42px] grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 py-[7px] text-fg no-underline hover:bg-raised"
                  >
                    <span className="font-mono text-sm wrap-anywhere">{r.name}</span>
                    <span className="text-muted">{kinds[r.kind].label}</span>
                  </a>
                </li>
              ))}
            </ul>
          );
        }}
      </Loaded>
    </Panel>
  );
}

function ScreenNotice({ screen }: { screen: ScreenId }) {
  const { notice, clear } = useNotice();
  const visible = notice && notice.screen === screen ? notice : null;
  // The live region stays in the page, so screen readers announce what appears in it.
  return (
    <div role="status" className="empty:hidden">
      {visible ? (
        <Note tone={visible.tone}>
          <span className="min-w-0 flex-1 wrap-anywhere">{visible.text}</span>
          <Button className="min-h-7" onClick={clear}>
            Dismiss
          </Button>
        </Note>
      ) : null}
    </div>
  );
}
