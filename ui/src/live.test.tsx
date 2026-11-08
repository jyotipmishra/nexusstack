// A live build shows real server status and nothing from the example data. Wherever the
// server doesn't provide data yet, it says so instead.
import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { DashboardApi, StatusApi } from "./api/types.ts";
import { createUnavailableResources } from "./api/unavailable.ts";
import { routes } from "./routes.ts";
import { renderApp } from "./test/render.tsx";

const status: StatusApi = {
  source: "live",
  getHealth: () => Promise.resolve(),
  getReadiness: () => Promise.resolve({ ready: true }),
  getStatus: () => Promise.resolve({ services: [{ name: "sqs", operations: { full: 9, partial: 4 } }], degraded: [] }),
};

const liveApi = (): DashboardApi => ({ status, resources: createUnavailableResources() });

// Values that exist only in the example data.
const exampleValues = [
  "Example data",
  "7 of 9",
  "6,523",
  "2.4 GB",
  "orders-dlq",
  "notifications",
  "invoices-dev",
  "cust-1001",
  "create-order",
  "POST /orders",
  "before-migration",
  "us-east-1",
  "000000000000",
  "Local admin",
];

function expectNoExampleData() {
  const text = document.body.textContent;
  for (const value of exampleValues) expect(text, `shows "${value}"`).not.toContain(value);
}

describe("live build", () => {
  it("shows live server status on the overview and nothing invented", async () => {
    renderApp("#/", liveApi());
    expect(await screen.findByText(/NexusStack doesn't provide service summaries, resource counts or alerts/)).toBeInTheDocument();
    const server = screen.getByRole("region", { name: "Server" });
    expect(within(server).getByText("Live from the admin API")).toBeInTheDocument();
    expect(await within(server).findByText("Responding")).toBeInTheDocument();
    await within(server).findByRole("table", { name: "API coverage by service" });

    expect(screen.queryByRole("table", { name: "Services" })).not.toBeInTheDocument();
    expect(screen.queryByText("services running")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save snapshot" })).not.toBeInTheDocument();
    expect(screen.getByText(/Live build\. Server status comes from the admin API/)).toBeInTheDocument();
    expect(await screen.findByText("Region and account not available yet")).toBeInTheDocument();
    expectNoExampleData();
  });

  it("shows no resource counts in the navigation, and marks services the server doesn't run", async () => {
    renderApp("#/", liveApi());
    const nav = screen.getByRole("navigation", { name: "Main" });
    expect(await within(nav).findByRole("link", { name: "S3, not built yet" })).toBeInTheDocument();
    expect(
      within(nav)
        .getAllByRole("link")
        .map((l) => l.textContent),
    ).toEqual(routes.map((r) => (r.service && r.service !== "sqs" ? `${r.label}Not built, not built yet` : r.label)));
  });

  it("lists the services the server doesn't run as not built in the coverage table", async () => {
    renderApp("#/", liveApi());
    const table = await screen.findByRole("table", { name: "API coverage by service" });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows.map((r) => r.firstChild?.textContent)).toEqual(["sqs", "s3", "dynamodb", "lambda"]);
    expect(within(rows[0]!).getByText("Running")).toBeInTheDocument();
    for (const row of rows.slice(1)) expect(within(row).getByText("Not built yet")).toBeInTheDocument();
  });

  it.each(routes.filter((r) => r.id !== "overview").map((r) => [r.label, r.id, r.service] as const))(
    "says what the %s screen is missing, with no controls",
    async (label, id, service) => {
      renderApp(`#/${id}`, liveApi());
      expect(await screen.findByRole("heading", { level: 1, name: label })).toBeInTheDocument();
      // Only SQS is built in this status, so the other service screens say they aren't.
      if (service && service !== "sqs") {
        expect(await screen.findByText(`NexusStack doesn't run ${label} yet, so there's nothing to show.`)).toBeInTheDocument();
        expect(screen.getByText("Not built yet.")).toBeInTheDocument();
      } else {
        expect(screen.getByText(/^NexusStack doesn't provide .+ to the dashboard yet\.$/)).toBeInTheDocument();
        expect(screen.getByText("Not available yet.")).toBeInTheDocument();
      }
      expect(screen.getByText(/So far, only server status on the Overview comes from NexusStack/)).toBeInTheDocument();
      const main = screen.getByRole("main");
      expect(within(main).queryAllByRole("button")).toEqual([]);
      expect(within(main).queryAllByRole("textbox")).toEqual([]);
      expect(within(main).queryAllByRole("searchbox")).toEqual([]);
      expectNoExampleData();
    },
  );

  it("says resources can't be searched yet", async () => {
    const { user } = renderApp("#/", liveApi());
    await user.type(screen.getByRole("searchbox", { name: "Search resources" }), "orders");
    const results = await screen.findByRole("region", { name: "Search results" });
    expect(await within(results).findByText(/NexusStack doesn't provide a list of resources to search/)).toBeInTheDocument();
  });

  it("moves focus to an unavailable screen's heading after navigating", async () => {
    const { user } = renderApp("#/", liveApi());
    await user.click(screen.getByRole("link", { name: "SQS" }));
    expect(await screen.findByRole("heading", { level: 1, name: "SQS" })).toHaveFocus();
    expect(screen.getByText("NexusStack doesn't provide queues and messages to the dashboard yet.")).toBeInTheDocument();
  });
});
