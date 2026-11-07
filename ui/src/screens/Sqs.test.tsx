import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { exampleApi, renderApp, rowsOf } from "../test/render.tsx";

describe("SQS", () => {
  it("opens the queue with failed messages and shows each queue's status", async () => {
    renderApp("#/sqs");
    await screen.findByRole("list", { name: "Queues" });
    const rows = rowsOf("Queues");
    expect(rows.map((r) => r.textContent)).toEqual([
      "orders, Waiting: 12, In progress: 2, Type: FIFO, Status: Active",
      "orders-dlq, Waiting: 4, In progress: 0, Type: Standard, Status: Failed items",
      "notifications, Waiting: 0, In progress: 0, Type: Standard, Status: Empty",
    ]);
    expect(rows[1]).toHaveAttribute("aria-pressed", "true");
    expect(await screen.findByRole("table", { name: "Messages waiting in orders-dlq" })).toBeInTheDocument();
    expect(rowsOf("Messages waiting in orders-dlq")).toHaveLength(4);
  });

  it("selects another queue", async () => {
    const { user } = renderApp("#/sqs");
    await user.click(await screen.findByRole("button", { name: /^orders,/ }));
    expect(location.hash).toBe("#/sqs/orders");
    await screen.findByRole("table", { name: "Messages waiting in orders" });
    expect(rowsOf("Messages waiting in orders")).toHaveLength(12);
  });

  it("opens the first queue when none needs attention", async () => {
    renderApp(
      "#/sqs",
      exampleApi((seed) => {
        seed.queues[1]!.messages = [];
      }),
    );
    expect(await screen.findByRole("button", { name: /^orders,/ })).toHaveAttribute("aria-pressed", "true");
  });

  it("sends a test message, which then waits in the queue", async () => {
    const { user } = renderApp("#/sqs/notifications");
    expect(await screen.findByText("No messages are waiting. Send a test message below.")).toBeInTheDocument();
    const body = screen.getByRole("textbox", { name: "Message body" });
    await user.clear(body);
    expect(screen.getByRole("button", { name: "Send message" })).toBeDisabled();
    await user.type(body, "<b>hello</b>");
    await user.click(screen.getByRole("button", { name: "Send message" }));
    expect(await screen.findByText("Sent 1 message to notifications.")).toBeInTheDocument();
    expect(
      await within(screen.getByRole("table", { name: "Messages waiting in notifications" })).findByText("<b>hello</b>"),
    ).toBeInTheDocument();
    expect(document.querySelector("main b + b, main td b")).toBeNull();
  });

  it("purges only after the queue's name is typed", async () => {
    const { user } = renderApp("#/sqs");
    expect(await screen.findByText(/This permanently deletes all 4 waiting messages/)).toBeInTheDocument();
    const purge = screen.getByRole("button", { name: "Purge messages" });
    const confirm = screen.getByRole("textbox", { name: "Type the queue name to confirm" });
    expect(purge).toBeDisabled();
    await user.type(confirm, "orders");
    expect(purge).toBeDisabled();
    await user.type(confirm, "-dlq");
    expect(purge).toBeEnabled();
    await user.click(purge);
    expect(await screen.findByText("Purged orders-dlq, deleting 4 messages.")).toBeInTheDocument();
    expect(await screen.findByText(/nothing to purge/)).toBeInTheDocument();
    expect(confirm).toHaveValue("");
  });

  it("uses the singular for one waiting message", async () => {
    renderApp(
      "#/sqs",
      exampleApi((seed) => seed.queues[1]!.messages.splice(1)),
    );
    expect(await screen.findByText(/deletes all 1 waiting message\./)).toBeInTheDocument();
  });

  it("filters queues and messages", async () => {
    const { user } = renderApp("#/sqs");
    await user.type(await screen.findByRole("searchbox", { name: "Filter queues" }), "notif");
    expect(rowsOf("Queues")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter queues" }), "zzz");
    expect(screen.getByText("No queues match this filter. Clear it to see them all.")).toBeInTheDocument();

    await user.type(screen.getByRole("searchbox", { name: "Filter messages" }), "o-1038");
    expect(rowsOf("Messages waiting in orders-dlq")).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter messages" }), "zzz");
    expect(screen.getByText("No messages match this filter. Clear it to see them all.")).toBeInTheDocument();
  });

  it("says what to do when there are no queues", async () => {
    renderApp(
      "#/sqs",
      exampleApi((seed) => {
        seed.queues = [];
      }),
    );
    expect(await screen.findByText(/There are no queues yet/)).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Purge" })).not.toBeInTheDocument();
    expect(within(screen.getByRole("main")).queryByRole("textbox")).not.toBeInTheDocument();
  });
});
