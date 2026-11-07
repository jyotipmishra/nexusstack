import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ApiError } from "../api/types.ts";
import { exampleApi, renderApp, rowsOf } from "../test/render.tsx";

const details = () => screen.getByRole("region", { name: "File details" });
const files = (bucket = "invoices-dev") => `Files in ${bucket}`;

describe("S3", () => {
  it("opens the first bucket with its first file selected", async () => {
    renderApp("#/s3");
    expect(
      await within(await screen.findByRole("radiogroup", { name: "Bucket" })).findByRole("radio", { name: "invoices-dev" }),
    ).toHaveAttribute("aria-checked", "true");
    await screen.findByRole("list", { name: files() });
    expect(rowsOf(files())[0]).toHaveAttribute("aria-pressed", "true");
    expect(rowsOf(files())[0]).toHaveAccessibleName(/^invoices\/2026-11\.pdf, Size: 214 KB, Last changed: /);
    expect(within(details()).getByText("Binary file. Preview not available.")).toBeInTheDocument();
    expect(within(details()).getByText("SSE-KMS")).toBeInTheDocument();
  });

  it("shows stored HTML as text and never renders it", async () => {
    const { user } = renderApp("#/s3");
    await user.click(await screen.findByRole("button", { name: /^reports\/summary\.html/ }));
    const preview = within(details()).getByLabelText("Contents of reports/summary.html, as plain text");
    expect(preview.textContent).toBe('<h1>Monthly summary</h1>\n<script src="chart.js"></script>');
    expect(preview.children).toHaveLength(0);
    expect(document.querySelector("main script, main h1 + h1")).toBeNull();
    expect(within(details()).getByRole("link", { name: "https://example.com/reports/summary" })).toHaveAttribute(
      "rel",
      "noopener noreferrer",
    );
  });

  it("shows an unsafe redirect as text, not a link", async () => {
    const { user } = renderApp(
      "#/s3",
      exampleApi((seed) => {
        seed.buckets["invoices-dev"]![0]!.redirect = "javascript:alert(1)";
      }),
    );
    await user.click(await screen.findByRole("button", { name: /^invoices\/2026-11\.pdf/ }));
    expect(within(details()).getByText("javascript:alert(1)").closest("a")).toBeNull();
    expect(within(details()).getByText(/Not a link/)).toBeInTheDocument();
  });

  it("switches buckets from the chips and from a link", async () => {
    const { user } = renderApp("#/s3");
    await user.click(await screen.findByRole("radio", { name: "assets-local" }));
    expect(location.hash).toBe("#/s3/assets-local");
    await screen.findByRole("list", { name: files("assets-local") });
    expect(rowsOf(files("assets-local")).map((r) => r.getAttribute("aria-pressed"))).toEqual(["true", "false"]);

    await user.click(screen.getByRole("radio", { name: "assets-local" }));
    expect(location.hash).toBe("#/s3/assets-local");
  });

  it("opens the bucket named in the address, or the first if it doesn't exist", async () => {
    renderApp("#/s3/lambda-artifacts");
    expect(await screen.findByRole("list", { name: files("lambda-artifacts") })).toBeInTheDocument();
  });

  it("falls back to the first bucket for an unknown name", async () => {
    renderApp("#/s3/<img src=x>");
    expect(await screen.findByRole("list", { name: files() })).toBeInTheDocument();
  });

  it("filters files by name, with an empty state", async () => {
    const { user } = renderApp("#/s3");
    await user.type(await screen.findByRole("searchbox", { name: "Filter by name" }), "PDF");
    expect(rowsOf(files())).toHaveLength(2);
    await user.type(screen.getByRole("searchbox", { name: "Filter by name" }), "zzz");
    expect(screen.getByText("No files match this filter. Clear it to see the whole bucket.")).toBeInTheDocument();
  });

  it("uploads an example file, selects it and clears the filter", async () => {
    const { user } = renderApp("#/s3");
    await user.type(await screen.findByRole("searchbox", { name: "Filter by name" }), "pdf");
    await user.click(screen.getByRole("button", { name: "Upload file" }));
    expect(await screen.findByText("Added uploads/example-1.csv to invoices-dev. This is example data.")).toBeInTheDocument();
    expect(screen.getByRole("searchbox", { name: "Filter by name" })).toHaveValue("");
    expect(await screen.findByRole("button", { name: /^uploads\/example-1\.csv/ })).toHaveAttribute("aria-pressed", "true");
    expect(within(details()).getByText("id,value 1,example", { normalizer: (t) => t.replace(/\s+/g, " ") })).toBeInTheDocument();
  });

  it("asks before deleting, saying what will be lost", async () => {
    const { user } = renderApp("#/s3");
    await screen.findByRole("list", { name: files() });
    await user.click(within(details()).getByRole("button", { name: "Delete file" }));
    expect(within(details()).getByText(/permanently removes it from/)).toHaveTextContent(
      "Deleting invoices/2026-11.pdf permanently removes it from invoices-dev. It can't be undone unless you restore a snapshot.",
    );
    await user.click(within(details()).getByRole("button", { name: "Cancel" }));
    expect(within(details()).queryByText(/permanently removes/)).not.toBeInTheDocument();

    await user.click(within(details()).getByRole("button", { name: "Delete file" }));
    await user.click(within(details()).getByRole("button", { name: "Delete file" }));
    expect(await screen.findByText("Deleted invoices/2026-11.pdf.")).toBeInTheDocument();
    expect(await within(details()).findByText("Select a file to see its details.")).toBeInTheDocument();
    expect(rowsOf(files())).toHaveLength(3);
  });

  it("reports a failed delete", async () => {
    const api = exampleApi();
    api.resources.deleteObject = () => Promise.reject(new ApiError("not-found", "There's no file named that."));
    const { user } = renderApp("#/s3", api);
    await screen.findByRole("list", { name: files() });
    await user.click(within(details()).getByRole("button", { name: "Delete file" }));
    await user.click(within(details()).getByRole("button", { name: "Delete file" }));
    expect(await screen.findByText("There's no file named that.")).toBeInTheDocument();
  });

  it("explains that downloads are attachments and this data is an example", async () => {
    const { user } = renderApp("#/s3");
    await screen.findByRole("list", { name: files() });
    await user.click(within(details()).getByRole("button", { name: "Download" }));
    expect(screen.getByText(/nothing was downloaded/)).toBeInTheDocument();
  });

  it("says what to do with an empty bucket", async () => {
    renderApp(
      "#/s3",
      exampleApi((seed) => {
        seed.buckets = { empty: [] };
      }),
    );
    expect(await screen.findByText("This bucket is empty. Upload a file to add one.")).toBeInTheDocument();
    expect(within(details()).getByText("Select a file to see its details.")).toBeInTheDocument();
  });

  it("says what to do when there are no buckets", async () => {
    renderApp(
      "#/s3",
      exampleApi((seed) => {
        seed.buckets = {};
      }),
    );
    expect(await screen.findByText(/There are no buckets yet/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Upload file" })).toBeDisabled();
  });
});
