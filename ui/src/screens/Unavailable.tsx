import type { ScreenId } from "../api/types.ts";
import { NotAvailable, PageHead } from "../components/ui.tsx";
import { routes } from "../routes.ts";
import { useServiceBuilt } from "../services.ts";
import { unavailableMessage } from "../api/unavailable.ts";

type ResourceScreen = Exclude<ScreenId, "overview">;

const screens: Record<ResourceScreen, { subtitle: string; provides: string }> = {
  s3: { subtitle: "Browse buckets and inspect stored files.", provides: "buckets and files" },
  dynamodb: { subtitle: "Query and edit items.", provides: "tables and items" },
  sqs: { subtitle: "Inspect queues, send test messages and clear them out.", provides: "queues and messages" },
  lambda: { subtitle: "See functions, warm containers and recent runs.", provides: "functions and their runs" },
  traces: { subtitle: "Follow one request across every service it touched.", provides: "traces" },
  logs: { subtitle: "Filter logs by level and service.", provides: "logs" },
  snapshots: { subtitle: "Save this environment and return to it whenever you need.", provides: "snapshots" },
  security: {
    subtitle: "How this instance is protected, and what has changed.",
    provides: "security settings, IAM audit results or the activity log",
  },
};

export const liveNote = "Live build. So far, only server status on the Overview comes from NexusStack.";

/**
 * A screen in a live build whose data the server doesn't provide yet. It shows no example
 * data and no controls, only what's missing.
 */
export function UnavailableScreen({ screen }: { screen: ResourceScreen }) {
  const { subtitle, provides } = screens[screen];
  const { label, service } = routes.find((r) => r.id === screen)!;
  const built = useServiceBuilt();
  return (
    <>
      <PageHead title={label} subtitle={subtitle} liveNote={liveNote} />
      {service !== undefined && built(service) === false ? (
        <NotAvailable title="Not built yet." message={`NexusStack doesn't run ${label} yet, so there's nothing to show.`} />
      ) : (
        <NotAvailable message={unavailableMessage(provides)} />
      )}
    </>
  );
}
