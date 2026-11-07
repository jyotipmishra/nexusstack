import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { exampleApi, renderApp, rowsOf } from "../test/render.tsx";

const items = (table = "orders") => `Items in ${table}`;
const editor = (name: string) => screen.getByRole("region", { name });

describe("DynamoDB", () => {
  it("lists the orders table's items and settings", async () => {
    renderApp("#/dynamodb");
    await screen.findByRole("list", { name: items() });
    expect(rowsOf(items())).toHaveLength(4);
    expect(screen.getByText("4 items ·", { exact: false })).toBeInTheDocument();
    const table = screen.getByRole("region", { name: "Table" });
    expect(within(table).getByText("status-index")).toBeInTheDocument();
    expect(within(table).getByText("order-events")).toBeInTheDocument();
  });

  it("queries by partition key and shows all items again", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.type(await screen.findByRole("textbox", { name: "Query by customerId" }), " cust-1001 ");
    await user.click(screen.getByRole("button", { name: "Run query" }));
    expect(await screen.findByText("2 items ·", { exact: false })).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Show all" }));
    expect(await screen.findByText("4 items ·", { exact: false })).toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Query by customerId" })).toHaveValue("");
  });

  it("says when a query finds nothing", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.type(await screen.findByRole("textbox", { name: "Query by customerId" }), "nobody");
    await user.click(screen.getByRole("button", { name: "Run query" }));
    expect(await screen.findByText("No items have customerId = nobody. Check the value, or show all items.")).toBeInTheDocument();
  });

  it("treats a blank query as showing everything", async () => {
    const { user } = renderApp("#/dynamodb");
    await screen.findByRole("list", { name: items() });
    await user.click(screen.getByRole("button", { name: "Run query" }));
    expect(screen.queryByRole("button", { name: "Show all" })).not.toBeInTheDocument();
  });

  it("filters the items shown", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.type(await screen.findByRole("searchbox", { name: "Filter" }), "paid");
    expect(rowsOf(items())).toHaveLength(1);
    await user.type(screen.getByRole("searchbox", { name: "Filter" }), "zzz");
    expect(screen.getByText("No items match this filter. Clear it to see every item.")).toBeInTheDocument();
  });

  it("adds an item once its keys are filled in", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.click(await screen.findByRole("button", { name: "Add item" }));
    const form = editor("New item");
    const add = within(form).getByRole("button", { name: "Add item" });
    expect(add).toBeDisabled();
    expect(within(form).getByText("Fill in customerId and orderId to save.")).toBeInTheDocument();

    await user.type(within(form).getByRole("textbox", { name: "customerId (key)" }), " cust-2000 ");
    await user.type(within(form).getByRole("textbox", { name: "orderId (key)" }), "o-2000");
    await user.type(within(form).getByRole("textbox", { name: "status" }), "pending");
    await user.click(add);

    expect(await screen.findByText("Added item cust-2000 / o-2000 to orders.")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "New item" })).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: /^cust-2000, orderId: o-2000, status: pending, total:$/ })).toBeInTheDocument();
  });

  it("keeps the form open and explains a duplicate key", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.click(await screen.findByRole("button", { name: "Add item" }));
    const form = editor("New item");
    await user.type(within(form).getByRole("textbox", { name: "customerId (key)" }), "cust-1001");
    await user.type(within(form).getByRole("textbox", { name: "orderId (key)" }), "o-1042");
    await user.click(within(form).getByRole("button", { name: "Add item" }));
    expect(await screen.findByText("An item with this key already exists. Edit it instead.")).toBeInTheDocument();
    expect(editor("New item")).toBeInTheDocument();

    await user.click(within(form).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("region", { name: "New item" })).not.toBeInTheDocument();
  });

  it("edits an item, keeping its key fixed", async () => {
    const { user } = renderApp("#/dynamodb");
    const row = await screen.findByRole("button", { name: /^cust-1002,/ });
    await user.click(row);
    expect(row).toHaveAttribute("aria-pressed", "true");
    const form = editor("Edit item");
    expect(within(form).getByRole("textbox", { name: "customerId (key)" })).toHaveAttribute("readonly");
    const status = within(form).getByRole("textbox", { name: "status" });
    await user.clear(status);
    await user.type(status, "cancelled");
    await user.click(within(form).getByRole("button", { name: "Save changes" }));
    expect(await screen.findByText("Saved item cust-1002 / o-1041.")).toBeInTheDocument();
    expect(await screen.findByRole("button", { name: /^cust-1002, orderId: o-1041, status: cancelled/ })).toBeInTheDocument();
  });

  it("switches tables and shows a table without a sort key, indexes or stream", async () => {
    const { user } = renderApp("#/dynamodb");
    await user.click(await screen.findByRole("button", { name: /^cust-1001, orderId: o-1042/ }));
    await user.click(screen.getByRole("radio", { name: "customers" }));
    expect(location.hash).toBe("#/dynamodb/customers");
    await screen.findByRole("list", { name: items("customers") });
    expect(screen.queryByRole("region", { name: "Edit item" })).not.toBeInTheDocument();
    const settings = within(screen.getByRole("region", { name: "Table" }));
    expect(settings.getAllByText("None")).toHaveLength(2);
    expect(settings.getAllByText("Off")).toHaveLength(2);

    await user.click(screen.getByRole("button", { name: "Add item" }));
    expect(within(editor("New item")).getByText("Fill in customerId to save.")).toBeInTheDocument();
  });

  it("shows a missing attribute as blank, in the list and the editor", async () => {
    const { user } = renderApp(
      "#/dynamodb",
      exampleApi((seed) => {
        seed.tables = [seed.tables[0]!];
        seed.tables[0]!.items = [{ customerId: "cust-1", orderId: "o-1", total: "$1.00" }];
        seed.tables[0]!.table.expiry = true;
      }),
    );
    const row = await screen.findByRole("button", { name: /^cust-1, orderId: o-1, status: ?, total: \$1\.00$/ });
    await user.click(row);
    expect(within(editor("Edit item")).getByRole("textbox", { name: "status" })).toHaveValue("");
    expect(screen.queryByRole("radiogroup", { name: "Table" })).not.toBeInTheDocument();
    expect(within(screen.getByRole("region", { name: "Table" })).getByText("On")).toBeInTheDocument();
  });

  it("says what to do with an empty table", async () => {
    renderApp(
      "#/dynamodb",
      exampleApi((seed) => {
        seed.tables[0]!.items = [];
      }),
    );
    expect(await screen.findByText("This table is empty. Add an item to get started.")).toBeInTheDocument();
  });

  it("says what to do when there are no tables", async () => {
    renderApp(
      "#/dynamodb",
      exampleApi((seed) => {
        seed.tables = [];
      }),
    );
    expect(await screen.findByText(/There are no tables yet/)).toBeInTheDocument();
    expect(screen.getByText("Query and edit items.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add item" })).toBeDisabled();
  });
});
