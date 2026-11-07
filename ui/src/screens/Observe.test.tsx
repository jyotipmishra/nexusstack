import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { exampleApi, renderApp, rowsOf } from "../test/render.tsx";

describe("Lambda", () => {
  it("lists functions with warm containers and their status", async () => {
    renderApp("#/lambda");
    await screen.findByRole("table", { name: "Functions" });
    expect(rowsOf("Functions").map((r) => r.textContent)).toEqual([
      "create-orderNode.js 242412Running",
      "send-receiptPython 3.131198Running",
      "resize-imageGo031Idle",
      "nightly-reportJava 2100Idle",
      "check-webhookLLRT00Idle",
    ]);
    expect(screen.getByText(/Memory limit is 512 MB per container/)).toBeInTheDocument();
  });

  it("lists recent runs with how they ended", async () => {
    renderApp("#/lambda");
    await screen.findByRole("table", { name: "Recent runs" });
    const rows = rowsOf("Recent runs");
    expect(rows[0]).toHaveTextContent("create-order3,000 msWarmTimed out");
    expect(rows[3]).toHaveTextContent("resize-image412 msColdSucceeded");
  });

  it("filters functions and runs", async () => {
    const { user } = renderApp("#/lambda");
    await user.type(await screen.findByRole("searchbox", { name: "Filter functions" }), "python");
    expect(rowsOf("Functions")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter functions" }), "zzz");
    expect(screen.getByText("No functions match this filter. Clear it to see them all.")).toBeInTheDocument();
    await user.type(await screen.findByRole("searchbox", { name: "Filter runs" }), "failed");
    expect(rowsOf("Recent runs")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter runs" }), "zzz");
    expect(screen.getByText("No runs match this filter. Clear it to see them all.")).toBeInTheDocument();
  });

  it("says what to do when there are no functions or runs", async () => {
    renderApp(
      "#/lambda",
      exampleApi((seed) => {
        seed.functions = [];
        seed.runs = [];
      }),
    );
    expect(await screen.findByText(/There are no functions yet/)).toBeInTheDocument();
    expect(await screen.findByText(/No runs yet/)).toBeInTheDocument();
  });
});

describe("Traces", () => {
  it("follows one request through each step, indented by caller", async () => {
    renderApp("#/traces");
    expect(await screen.findByRole("heading", { level: 2, name: "POST /orders" })).toBeInTheDocument();
    expect(screen.getByText("84 ms · 5 steps")).toBeInTheDocument();
    const rows = rowsOf("Steps in POST /orders");
    expect(rows.map((r) => within(r).getAllByRole("cell")[2]!.textContent)).toEqual(["84 ms", "77 ms", "7 ms", "37 ms", "6 ms"]);
    expect(rows[2]).toHaveTextContent("Starts at 12 ms");
  });

  it("filters steps by service", async () => {
    const { user } = renderApp("#/traces");
    await user.type(await screen.findByRole("searchbox", { name: "Filter by service" }), "dynamo");
    expect(rowsOf("Steps in POST /orders")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter by service" }), "zzz");
    expect(screen.getByText("No steps match this filter. Clear it to see the whole request.")).toBeInTheDocument();
  });

  it("handles deeply nested steps and a single step", async () => {
    renderApp(
      "#/traces",
      exampleApi((seed) => {
        seed.trace.spans = [{ id: "deep", service: "SNS", operation: "Publish", startMs: 0, durationMs: 0, depth: 9 }];
      }),
    );
    expect(await screen.findByText("84 ms · 1 step")).toBeInTheDocument();
  });
});

describe("Logs", () => {
  it("filters by level and by service", async () => {
    const { user } = renderApp("#/logs");
    await screen.findByRole("table", { name: "Log entries" });
    expect(rowsOf("Log entries")).toHaveLength(6);

    const level = screen.getByRole("radiogroup", { name: "Level" });
    await user.click(within(level).getByRole("radio", { name: "Warn" }));
    expect(rowsOf("Log entries").map((r) => within(r).getAllByRole("cell")[2]!.textContent)).toEqual(["SQS", "IAM"]);

    const service = screen.getByRole("radiogroup", { name: "Service" });
    await user.click(within(service).getByRole("radio", { name: "Lambda" }));
    expect(screen.getByText("No logs match these filters. Choose All to see everything.")).toBeInTheDocument();

    await user.click(within(level).getByRole("radio", { name: "All" }));
    expect(rowsOf("Log entries")).toHaveLength(2);
  });

  it("says when there are no logs", async () => {
    renderApp(
      "#/logs",
      exampleApi((seed) => {
        seed.logs = [];
      }),
    );
    expect(await screen.findByText("No logs yet. Calls to any service appear here.")).toBeInTheDocument();
  });
});

describe("Snapshots", () => {
  it("restores only after the snapshot's name is typed, saying what will be lost", async () => {
    const { user } = renderApp("#/snapshots");
    await user.click(await screen.findByRole("button", { name: "Restore seed-data" }));
    const confirm = screen.getByRole("region", { name: "Confirm restore" });
    expect(confirm).toHaveTextContent("Restoring seed-data replaces everything currently stored. Unsaved data will be lost.");
    const restore = within(confirm).getByRole("button", { name: "Restore and replace" });
    expect(restore).toBeDisabled();

    await user.type(within(confirm).getByRole("textbox", { name: "Type the snapshot name to confirm" }), "seed-data");
    await user.click(restore);
    expect(await screen.findByText("Restored seed-data. This is example data, so nothing changed.")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Confirm restore" })).not.toBeInTheDocument();
  });

  it("cancels a restore", async () => {
    const { user } = renderApp("#/snapshots");
    await user.click(await screen.findByRole("button", { name: "Restore clean-install" }));
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("region", { name: "Confirm restore" })).not.toBeInTheDocument();
  });

  it("saves new snapshots at the top of the list", async () => {
    const { user } = renderApp("#/snapshots");
    await user.click(await screen.findByRole("button", { name: "Save snapshot" }));
    await screen.findByText("Saved snapshot snapshot-1.");
    expect(rowsOf("Saved snapshots")[0]).toHaveTextContent("snapshot-1Just now186 MB");
  });

  it("filters snapshots and says what to do when there are none", async () => {
    const { user } = renderApp("#/snapshots");
    await user.type(await screen.findByRole("searchbox", { name: "Filter snapshots" }), "seed");
    expect(rowsOf("Saved snapshots")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter snapshots" }), "zzz");
    expect(screen.getByText("No snapshots match this filter. Clear it to see them all.")).toBeInTheDocument();
  });

  it("says what to do when there are no snapshots", async () => {
    renderApp(
      "#/snapshots",
      exampleApi((seed) => {
        seed.snapshots = [];
      }),
    );
    expect(await screen.findByText(/No snapshots yet/)).toBeInTheDocument();
  });
});

describe("Security", () => {
  it("warns that the settings shown are examples", async () => {
    renderApp("#/security");
    expect(await screen.findByText(/These are example settings, not this instance's/)).toBeInTheDocument();
  });

  it("shows protections, IAM audit results and the activity log", async () => {
    renderApp("#/security");
    await screen.findByRole("table", { name: "Protection" });
    expect(rowsOf("Protection")).toHaveLength(6);
    const iam = screen.getByRole("region", { name: "IAM checks" });
    expect(within(iam).getByText("Audit mode")).toBeInTheDocument();
    expect(within(iam).getByText(/3 calls in the last hour would be denied under enforcement/)).toBeInTheDocument();
    expect(within(iam).getByLabelText("Example of a call that would be denied")).toHaveTextContent("s3:DeleteObject on invoices-dev/*");
    await screen.findByRole("table", { name: "Activity log" });
    expect(rowsOf("Activity log")).toHaveLength(3);
  });

  it("shows unsafe settings and enforced IAM checks", async () => {
    renderApp(
      "#/security",
      exampleApi((seed) => {
        seed.security.protections = [{ name: "Privileged containers", status: "Allowed", safe: false }];
        seed.security.iam = { mode: "enforce", wouldDenyLastHour: 1, example: null };
      }),
    );
    expect(await screen.findByText("Allowed")).toBeInTheDocument();
    const iam = screen.getByRole("region", { name: "IAM checks" });
    expect(within(iam).getByText("Enforced")).toBeInTheDocument();
    expect(within(iam).getByText("Calls denied in the last hour: 1.")).toBeInTheDocument();
    expect(within(iam).queryByLabelText("Example of a call that would be denied")).not.toBeInTheDocument();
  });

  it("says when no calls would be denied", async () => {
    renderApp(
      "#/security",
      exampleApi((seed) => {
        seed.security.iam.wouldDenyLastHour = 0;
        seed.activity = [];
      }),
    );
    expect(await screen.findByText("No calls in the last hour would be denied.")).toBeInTheDocument();
    expect(await screen.findByText(/Nothing has changed yet/)).toBeInTheDocument();
  });

  it("filters protections and activity", async () => {
    const { user } = renderApp("#/security");
    await user.type(await screen.findByRole("searchbox", { name: "Filter" }), "blocked");
    expect(rowsOf("Protection")).toHaveLength(3);
    await user.type(screen.getByRole("searchbox", { name: "Filter" }), "zzz");
    expect(screen.getByText("No protections match this filter. Clear it to see them all.")).toBeInTheDocument();
    await user.type(screen.getByRole("searchbox", { name: "Filter activity" }), "snapshot");
    expect(rowsOf("Activity log")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter activity" }), "zzz");
    expect(screen.getByText("No activity matches this filter. Clear it to see everything.")).toBeInTheDocument();
  });
});
