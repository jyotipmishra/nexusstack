import { describe, expect, it } from "vitest";
import { consumeFocusRequest, hrefFor, navigate, parseHash, requestFocusFor, routes } from "./routes.ts";

describe("routes", () => {
  it("lists all nine screens from the spec", () => {
    expect(routes.map((r) => r.label)).toEqual(["Overview", "S3", "DynamoDB", "SQS", "Lambda", "Traces", "Logs", "Snapshots", "Security"]);
  });

  it("round-trips a screen and a resource name through the URL", () => {
    const name = "a b/c?#%";
    expect(parseHash(hrefFor("s3", name))).toEqual({ screen: "s3", param: name });
    expect(parseHash(hrefFor("sqs"))).toEqual({ screen: "sqs" });
  });

  it.each(["", "#", "#/", "#/nowhere", "#/__proto__", "#/constructor/x"])("treats %j as the overview", (hash) => {
    expect(parseHash(hash)).toEqual({ screen: "overview" });
  });

  it("ignores a resource name that isn't valid URL encoding", () => {
    expect(parseHash("#/s3/%E0%A4%A")).toEqual({ screen: "s3" });
  });

  it("moves focus only when the screen changes", () => {
    navigate("s3", "invoices-dev");
    expect(location.hash).toBe("#/s3/invoices-dev");
    expect(consumeFocusRequest()).toBe(true);
    expect(consumeFocusRequest()).toBe(false);

    navigate("s3", "assets-local");
    expect(consumeFocusRequest()).toBe(false);

    requestFocusFor("logs");
    expect(consumeFocusRequest()).toBe(true);
  });
});
