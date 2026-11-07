import { useMutation, useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useState, type ReactNode } from "react";
import type { DashboardApi, ScreenId } from "./api/types.ts";
import { errorMessage } from "./components/ui.tsx";

const ApiContext = createContext<DashboardApi | null>(null);

export function ApiProvider({ api, children }: { api: DashboardApi; children: ReactNode }) {
  return <ApiContext value={api}>{children}</ApiContext>;
}

export function useApi(): DashboardApi {
  const api = useContext(ApiContext);
  if (!api) throw new Error("useApi needs an ApiProvider");
  return api;
}

export interface Notice {
  text: string;
  tone: "info" | "crit";
  /** Notices belong to the screen that raised them and disappear when the user moves on. */
  screen: ScreenId;
}

interface NoticeState {
  notice: Notice | null;
  show: (notice: Notice) => void;
  clear: () => void;
}

const NoticeContext = createContext<NoticeState | null>(null);

export function NoticeProvider({ children }: { children: ReactNode }) {
  const [notice, setNotice] = useState<Notice | null>(null);
  return <NoticeContext value={{ notice, show: setNotice, clear: () => setNotice(null) }}>{children}</NoticeContext>;
}

export function useNotice(): NoticeState {
  const state = useContext(NoticeContext);
  if (!state) throw new Error("useNotice needs a NoticeProvider");
  return state;
}

/**
 * Runs a change through the API. On success it refreshes every list and shows the message
 * the job returns. On failure it shows the error.
 */
export function useChange(screen: ScreenId) {
  const client = useQueryClient();
  const { show } = useNotice();
  const mutation = useMutation({
    mutationFn: (job: () => Promise<string>) => job(),
    onSuccess: async (text) => {
      show({ text, tone: "info", screen });
      await client.invalidateQueries();
    },
    onError: (error) => show({ text: errorMessage(error), tone: "crit", screen }),
  });
  return {
    run: (job: () => Promise<string>) =>
      mutation.mutateAsync(job).then(
        () => true,
        () => false,
      ),
    pending: mutation.isPending,
  };
}
