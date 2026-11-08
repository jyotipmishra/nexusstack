// Which services the server actually runs. The dashboard has screens for services that
// aren't built yet, and in a live build it marks them so they don't look active.
import { useQuery } from "@tanstack/react-query";
import type { StatusApi } from "./api/types.ts";
import { useApi } from "./context.tsx";

/** The query for the server's status, shared by every part of the page that reads it. */
export function statusQuery(status: StatusApi) {
  return {
    queryKey: ["server", "status"],
    queryFn: () => status.getStatus(),
    refetchInterval: status.source === "live" ? 15_000 : false,
  } as const;
}

/**
 * Returns a check of whether the server runs a service, by the name the server reports it
 * under. The check answers undefined when that isn't known: while the status loads, when it
 * can't be read, and in an example build, whose example status doesn't describe its example
 * resources.
 */
export function useServiceBuilt(): (service: string) => boolean | undefined {
  const { status } = useApi();
  const { data } = useQuery(statusQuery(status));
  return (service) => (status.source === "live" && data ? data.services.some((s) => s.name === service) : undefined);
}
