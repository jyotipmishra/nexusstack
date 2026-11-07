import { QueryClient } from "@tanstack/react-query";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App.tsx";
import { createApi } from "./api/index.ts";
import { shouldRetry } from "./api/retry.ts";
import { applyTheme, storedTheme } from "./lib/theme.ts";
import "./styles/index.css";

// Apply a saved theme before the first render, so the page doesn't flash the other one.
applyTheme(storedTheme());

const client = new QueryClient({ defaultOptions: { queries: { staleTime: 5_000, retry: shouldRetry } } });
const root = document.getElementById("root");
if (!root) throw new Error("The page has no #root element.");

createRoot(root).render(
  <StrictMode>
    <App api={createApi()} client={client} />
  </StrictMode>,
);
