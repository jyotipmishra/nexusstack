import { renderHook, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { useApi, useNotice } from "./context.tsx";
import { themeStorageKey } from "./lib/theme.ts";
import { exampleApi, never, renderApp, rowsOf } from "./test/render.tsx";

describe("dashboard shell", () => {
  it("opens on the overview and labels example data", async () => {
    renderApp();
    expect(await screen.findByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
    expect(screen.getAllByText("Example data").length).toBeGreaterThan(1);
    expect(await screen.findByText("000000000000")).toBeInTheDocument();
  });

  it("shows unknown addresses as the overview", async () => {
    renderApp("#/not-a-screen");
    expect(await screen.findByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
  });

  it("lists every screen, marks the current one and counts resources", async () => {
    renderApp("#/sqs");
    const nav = screen.getByRole("navigation", { name: "Main" });
    const links = within(nav).getAllByRole("link");
    expect(links.map((l) => l.getAttribute("href"))).toEqual([
      "#/overview",
      "#/s3",
      "#/dynamodb",
      "#/sqs",
      "#/lambda",
      "#/traces",
      "#/logs",
      "#/snapshots",
      "#/security",
    ]);
    expect(within(nav).getByRole("link", { name: /SQS/ })).toHaveAttribute("aria-current", "page");
    expect(await within(nav).findByRole("link", { name: "Lambda, 5 functions" })).toBeInTheDocument();
    expect(within(nav).getByRole("link", { name: "S3, 3 buckets" })).toBeInTheDocument();
  });

  it("moves focus to the new screen's heading after navigating", async () => {
    const { user } = renderApp();
    await screen.findByRole("heading", { level: 1, name: "Overview" });
    await user.click(screen.getByRole("link", { name: /Logs/ }));
    const heading = await screen.findByRole("heading", { level: 1, name: "Logs" });
    expect(heading).toHaveFocus();
  });

  it("finds resources by name and jumps to them", async () => {
    const { user } = renderApp();
    await user.type(screen.getByRole("searchbox", { name: "Search resources" }), "ORDERS");
    const results = await screen.findByRole("region", { name: "Search results" });
    expect(within(results).getByRole("heading", { name: "Results for “ORDERS”" })).toBeInTheDocument();
    expect(
      within(results)
        .getAllByRole("link")
        .map((l) => l.textContent),
    ).toEqual(["ordersDynamoDB table", "ordersSQS queue", "orders-dlqSQS queue"]);

    await user.click(within(results).getByRole("link", { name: /ordersSQS queue/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "SQS" })).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Search results" })).not.toBeInTheDocument();
    expect(within(await screen.findByRole("list", { name: "Queues" })).getByRole("button", { name: /^orders,/ })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
  });

  it("opens a function's screen from search", async () => {
    const { user } = renderApp();
    await user.type(screen.getByRole("searchbox", { name: "Search resources" }), "resize");
    await user.click(await screen.findByRole("link", { name: /resize-image/ }));
    expect(location.hash).toBe("#/lambda");
  });

  it("shows that search is loading until the resource list arrives", async () => {
    const api = exampleApi();
    api.resources.listResources = never;
    const { user } = renderApp("#/", api);
    await user.type(screen.getByRole("searchbox", { name: "Search resources" }), "orders");
    const results = await screen.findByRole("region", { name: "Search results" });
    expect(within(results).getByText("Loading…")).toBeInTheDocument();
  });

  it("says when nothing matches, and clears the search", async () => {
    const { user } = renderApp();
    const box = screen.getByRole("searchbox", { name: "Search resources" });
    await user.type(box, "zzz");
    expect(await screen.findByText(/Nothing matches/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Clear" }));
    expect(box).toHaveValue("");

    await user.type(box, "zzz");
    await user.keyboard("{Escape}");
    expect(box).toHaveValue("");
    await user.type(box, "a");
    await user.keyboard("b");
    expect(box).toHaveValue("ab");
  });

  it("clears the search when the user navigates", async () => {
    const { user } = renderApp();
    const box = screen.getByRole("searchbox", { name: "Search resources" });
    await user.type(box, "orders");
    await user.click(screen.getByRole("link", { name: /Traces/ }));
    expect(box).toHaveValue("");
  });

  it("switches theme and remembers the choice", async () => {
    const { user } = renderApp();
    const theme = screen.getByRole("radiogroup", { name: "Theme" });
    const light = within(theme).getByRole("radio", { name: "Light" });
    const dark = within(theme).getByRole("radio", { name: "Dark" });
    expect(light).toHaveAttribute("aria-checked", "true");

    await user.click(dark);
    expect(dark).toHaveAttribute("aria-checked", "true");
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(localStorage.getItem(themeStorageKey)).toBe("dark");

    await user.click(dark);
    expect(dark).toHaveAttribute("aria-checked", "true");
    expect(Object.keys(localStorage)).toEqual([themeStorageKey]);
  });

  it("skips straight to the content", async () => {
    const { user } = renderApp();
    await user.click(screen.getByRole("button", { name: "Skip to content" }));
    expect(screen.getByRole("main")).toHaveFocus();
  });

  it("shows notices on the screen that raised them until dismissed or left", async () => {
    const { user } = renderApp("#/snapshots");
    await user.click(await screen.findByRole("button", { name: "Save snapshot" }));
    const status = screen.getAllByRole("status").find((s) => s.textContent?.includes("Saved snapshot snapshot-1."));
    expect(status).toBeDefined();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText("Saved snapshot snapshot-1.")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Save snapshot" }));
    expect(await screen.findByText("Saved snapshot snapshot-2.")).toBeInTheDocument();
    await user.click(screen.getByRole("link", { name: /Logs/ }));
    expect(screen.queryByText("Saved snapshot snapshot-2.")).not.toBeInTheDocument();
  });

  it("records dashboard changes in the activity log", async () => {
    const { user } = renderApp("#/snapshots");
    await user.click(await screen.findByRole("button", { name: "Save snapshot" }));
    await screen.findByText("Saved snapshot snapshot-1.");
    await user.click(screen.getByRole("link", { name: /Security/ }));
    await screen.findByRole("table", { name: "Activity log" });
    expect(rowsOf("Activity log")[0]).toHaveTextContent("Just nowSaved snapshot snapshot-1Local admin");
  });
});

describe("context hooks", () => {
  it("need their providers", () => {
    expect(() => renderHook(() => useApi())).toThrow(/ApiProvider/);
    expect(() => renderHook(() => useNotice())).toThrow(/NoticeProvider/);
  });

  it("can be given a custom API", () => {
    expect(exampleApi().resources.source).toBe("example");
  });
});
