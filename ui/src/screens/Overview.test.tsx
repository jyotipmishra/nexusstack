import { screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ApiError, type StatusApi } from "../api/types.ts";
import { exampleApi, never, renderApp, rowsOf } from "../test/render.tsx";

function withStatus(status: StatusApi) {
  return { ...exampleApi(), status };
}

const healthyLive: StatusApi = {
  source: "live",
  getHealth: () => Promise.resolve(),
  getReadiness: () => Promise.resolve({ ready: true }),
  getStatus: () => Promise.resolve({ services: [{ name: "sqs", operations: { full: 2 } }], degraded: [] }),
};

describe("overview", () => {
  it("shows the headline figures from the design", async () => {
    renderApp();
    const facts = await screen.findByText("services running");
    const list = facts.closest("dl")!;
    expect(within(list).getByText("7 of 9")).toBeInTheDocument();
    expect(within(list).getByText("28")).toBeInTheDocument();
    expect(within(list).getByText("6,523")).toBeInTheDocument();
    expect(within(list).getByText("2.4 GB")).toBeInTheDocument();
    expect(within(list).getByText("of 20 GB storage used")).toBeInTheDocument();
  });

  it("flags failed messages and links to the queue", async () => {
    const { user } = renderApp();
    expect(await screen.findByText("orders-dlq has 4 failed messages.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Inspect queue" }));
    expect(location.hash).toBe("#/sqs/orders-dlq");
    expect(await screen.findByRole("heading", { level: 1, name: "SQS" })).toHaveFocus();
  });

  it("uses the singular for one failed message", async () => {
    renderApp(
      "#/",
      exampleApi((seed) => seed.queues[1]!.messages.splice(1)),
    );
    expect(await screen.findByText("orders-dlq has 1 failed message.")).toBeInTheDocument();
  });

  it("lists services with a status word and shape, linking those with a screen", async () => {
    const { user } = renderApp();
    await screen.findByRole("table", { name: "Services" });
    const rows = rowsOf("Services");
    expect(rows).toHaveLength(9);
    expect(rows[2]).toHaveTextContent("SQSNeeds attention3 queues982Full");
    expect(within(rows[4]!).queryByRole("link")).not.toBeInTheDocument();

    await user.click(within(rows[1]!).getByRole("link", { name: "DynamoDB" }));
    expect(await screen.findByRole("heading", { level: 1, name: "DynamoDB" })).toHaveFocus();
  });

  it("filters services, with an empty state saying what to do", async () => {
    const { user } = renderApp();
    await user.type(await screen.findByRole("searchbox", { name: "Filter services" }), "idle");
    expect(rowsOf("Services").map((r) => r.textContent)).toEqual(["EventBridgeIdle1 bus0Partial"]);
    await user.clear(screen.getByRole("searchbox", { name: "Filter services" }));
    await user.type(screen.getByRole("searchbox", { name: "Filter services" }), "zzz");
    expect(screen.getByText("No services match this filter. Clear it to see them all.")).toBeInTheDocument();
  });

  it("saves a snapshot from the overview", async () => {
    const { user } = renderApp();
    await user.click(await screen.findByRole("button", { name: "Save snapshot" }));
    expect(await screen.findByText("Saved snapshot snapshot-1.")).toBeInTheDocument();
  });

  it("shows a loading state, then an error that can be retried", async () => {
    const api = exampleApi();
    const real = api.resources.getOverview.bind(api.resources);
    const getOverview = vi
      .fn<typeof real>()
      .mockReturnValueOnce(never())
      .mockRejectedValueOnce(new ApiError("failed", "The admin API returned an error (HTTP 500)."))
      .mockImplementation(real);
    api.resources.getOverview = getOverview;

    const first = renderApp("#/", api);
    expect(await screen.findByText("Loading…")).toBeInTheDocument();
    first.unmount();

    const { user } = renderApp("#/", api);
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("The admin API returned an error (HTTP 500).");
    await user.click(within(alert).getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("7 of 9")).toBeInTheDocument();
  });

  it("shows a generic message for an unexpected error", async () => {
    const api = exampleApi();
    api.resources.getOverview = () => Promise.reject(new Error("boom"));
    renderApp("#/", api);
    expect(await screen.findByRole("alert")).toHaveTextContent("Something went wrong. Try again.");
  });
});

describe("overview server panel", () => {
  it("labels example server status as example data", async () => {
    renderApp();
    const panel = (await screen.findByRole("heading", { name: "Server" })).closest("section")!;
    expect(within(panel).getByText("Example data")).toBeInTheDocument();
    expect(await within(panel).findByText("Responding")).toBeInTheDocument();
    expect(within(panel).getByText("Ready")).toBeInTheDocument();
    expect(within(panel).getByText("All healthy")).toBeInTheDocument();
    expect(screen.getByText(/Not from your instance/)).toBeInTheDocument();
  });

  it("labels live server status, counts missing levels as zero, and lists services that aren't built", async () => {
    renderApp("#/", withStatus(healthyLive));
    const panel = (await screen.findByRole("heading", { name: "Server" })).closest("section")!;
    expect(within(panel).getByText("Live from the admin API")).toBeInTheDocument();
    expect(screen.getByText(/Server status is live from the admin API/)).toBeInTheDocument();
    await within(panel).findByRole("table", { name: "API coverage by service" });
    const rows = rowsOf("API coverage by service").map((r) => r.textContent);
    expect(rows).toEqual([
      "sqsRunning2000",
      ...["s3", "dynamodb", "lambda"].map((name) => `${name}Not built yet${"–Not built".repeat(4)}`),
    ]);
  });

  it("shows degraded readiness and failing background tasks", async () => {
    renderApp(
      "#/",
      withStatus({
        ...healthyLive,
        getReadiness: () => Promise.resolve({ ready: false, failing: ["sqs", "outbox"] }),
        getStatus: () => Promise.resolve({ services: [], degraded: ["outbox"] }),
      }),
    );
    expect(await screen.findByText("Degraded")).toBeInTheDocument();
    expect(screen.getByText("sqs, outbox")).toBeInTheDocument();
    expect(await screen.findByText("Failing: outbox")).toBeInTheDocument();
    // A server that reports no services runs none of the ones the dashboard has screens for.
    const table = await screen.findByRole("table", { name: "API coverage by service" });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows.map((r) => r.firstChild?.textContent)).toEqual(["s3", "dynamodb", "sqs", "lambda"]);
  });

  it("explains each request that fails, such as status needing sign-in", async () => {
    renderApp(
      "#/",
      withStatus({
        ...healthyLive,
        getHealth: () => Promise.reject(new ApiError("unreachable", "Can't reach the admin API.")),
        getReadiness: () => Promise.reject(new ApiError("forbidden", "Refused this address.")),
        getStatus: () => Promise.reject(new ApiError("unauthorized", "Sign-in isn't built yet.")),
      }),
    );
    expect(await screen.findByText("Can't reach the admin API.")).toBeInTheDocument();
    expect(await screen.findByText("Refused this address.")).toBeInTheDocument();
    expect(await screen.findByText("Sign-in isn't built yet.")).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "API coverage by service" })).not.toBeInTheDocument();
  });

  it("shows that it's checking while requests are in flight", async () => {
    renderApp("#/", withStatus({ source: "live", getHealth: never, getReadiness: never, getStatus: never }));
    expect(await screen.findAllByText("Checking…")).toHaveLength(3);
  });
});
