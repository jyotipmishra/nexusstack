// The route registry. Navigation is built from it, and the end-to-end tests run axe, both
// themes and the script-injection checks on every entry, so a new screen gets them all.
import { useSyncExternalStore } from "react";
import type { ResourceKind, ScreenId } from "./api/types.ts";

export interface Route {
  id: ScreenId;
  label: string;
  group: "Home" | "Services" | "Observe" | "Manage";
  /** SVG path data for the 24x24 icon. */
  icon: string;
  /** The kind of resource counted next to the label. */
  counts?: ResourceKind;
  /** The service this screen manages, by the name the server reports it under. */
  service?: string;
}

export const routes: readonly Route[] = [
  { id: "overview", label: "Overview", group: "Home", icon: "M3 11l9-7 9 7M5 10v10h14V10" },
  {
    id: "s3",
    label: "S3",
    group: "Services",
    counts: "bucket",
    service: "s3",
    icon: "M4 7c0-3 16-3 16 0l-2 13c0 2-12 2-12 0zM4 7c0 3 16 3 16 0",
  },
  {
    id: "dynamodb",
    label: "DynamoDB",
    group: "Services",
    counts: "table",
    service: "dynamodb",
    icon: "M4 6c0-4 16-4 16 0v12c0 4-16 4-16 0zM4 6c0 4 16 4 16 0M4 12c0 4 16 4 16 0",
  },
  { id: "sqs", label: "SQS", group: "Services", counts: "queue", service: "sqs", icon: "M3 6h18M3 12h18M3 18h12" },
  {
    id: "lambda",
    label: "Lambda",
    group: "Services",
    counts: "function",
    service: "lambda",
    icon: "M6 20c4 0 4-16 8-16M7 11h8M13 20l6-8M13 12l6 8",
  },
  { id: "traces", label: "Traces", group: "Observe", icon: "M4 5h10M8 12h12M6 19h8" },
  { id: "logs", label: "Logs", group: "Observe", icon: "M6 3h9l4 4v14H6zM9 12h7M9 16h7" },
  { id: "snapshots", label: "Snapshots", group: "Manage", icon: "M12 7v5l3 2M4 12a8 8 0 1 0 2.5-5.8L4 8.5V4" },
  { id: "security", label: "Security", group: "Manage", icon: "M6 11h12v9H6zM8.5 11V7.5a3.5 3.5 0 0 1 7 0V11" },
];

export const groups = ["Home", "Services", "Observe", "Manage"] as const;

export interface Location {
  screen: ScreenId;
  /** The selected resource, such as a bucket name. Untrusted: it comes from the URL. */
  param?: string;
}

export function hrefFor(screen: ScreenId, param?: string): string {
  return `#/${screen}${param === undefined ? "" : `/${encodeURIComponent(param)}`}`;
}

export function parseHash(hash: string): Location {
  const path = hash.replace(/^#\/?/, "");
  const slash = path.indexOf("/");
  const id = slash < 0 ? path : path.slice(0, slash);
  const route = routes.find((r) => r.id === id);
  if (!route) return { screen: "overview" };
  if (slash < 0) return { screen: route.id };
  try {
    return { screen: route.id, param: decodeURIComponent(path.slice(slash + 1)) };
  } catch {
    return { screen: route.id };
  }
}

let focusRequested = false;

/** Goes to a screen. Moving to a different screen puts focus on its heading. */
export function navigate(screen: ScreenId, param?: string): void {
  requestFocusFor(screen);
  location.hash = hrefFor(screen, param);
}

/** Records a selection in the address without adding a history entry. */
export function replaceLocation(screen: ScreenId, param: string): void {
  location.replace(hrefFor(screen, param));
}

/** Call before following a link to a screen, so its heading takes focus. */
export function requestFocusFor(screen: ScreenId): void {
  focusRequested = screen !== parseHash(location.hash).screen;
}

/** True once after a move to a different screen. */
export function consumeFocusRequest(): boolean {
  const requested = focusRequested;
  focusRequested = false;
  return requested;
}

function subscribe(onChange: () => void): () => void {
  addEventListener("hashchange", onChange);
  return () => removeEventListener("hashchange", onChange);
}

const currentHash = () => location.hash;

export function useLocation(): Location {
  return parseHash(useSyncExternalStore(subscribe, currentHash));
}
