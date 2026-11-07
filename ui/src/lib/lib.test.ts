import { describe, expect, it } from "vitest";
import { filterRows } from "./filter.ts";
import { formatBytes, formatClock, formatCount, formatWhen, plural } from "./format.ts";
import { safeHttpUrl } from "./safeUrl.ts";

describe("formatBytes", () => {
  it.each([
    [512, "512 B"],
    [48 * 1024, "48 KB"],
    [184 * 1024 * 1024, "184 MB"],
    [3.2 * 1024 * 1024, "3.2 MB"],
    [2.4 * 1024 ** 3, "2.4 GB"],
    [20 * 1024 ** 3, "20 GB"],
  ])("formats %d bytes as %s", (bytes, text) => {
    expect(formatBytes(bytes)).toBe(text);
  });
});

describe("counts", () => {
  it("groups thousands", () => expect(formatCount(6523)).toBe("6,523"));
  it("uses the singular for one", () => expect(plural(1, "item", "items")).toBe("1 item"));
  it("uses the plural otherwise", () => expect(plural(1204, "item", "items")).toBe("1,204 items"));
});

describe("times", () => {
  const now = new Date(2026, 10, 8, 14, 22, 0);
  const at = (d: number, h: number, m: number, s = 0) => new Date(2026, 10, d, h, m, s).toISOString();

  it("says just now for the last minute", () => {
    expect(formatWhen(at(8, 14, 21, 30), now)).toBe("Just now");
    expect(formatClock(at(8, 14, 21, 30), now)).toBe("Just now");
  });
  it("names today and yesterday", () => {
    expect(formatWhen(at(8, 13, 42), now)).toBe("Today, 13:42");
    expect(formatWhen(at(7, 16, 55), now)).toBe("Yesterday, 16:55");
  });
  it("gives the date for anything older", () => {
    expect(formatWhen(at(1, 8, 12), now)).toBe("Nov 1, 08:12");
  });
  it("gives a clock time with seconds", () => {
    expect(formatClock(at(8, 9, 15, 2), now)).toBe("09:15:02");
  });
});

describe("safeHttpUrl", () => {
  it.each(["https://example.com/a?b=1", "http://localhost:4750/x"])("allows %s", (url) => {
    expect(safeHttpUrl(url)).toBe(url);
  });

  it.each([
    "javascript:alert(1)",
    "JAVASCRIPT:alert(1)",
    " javascript:alert(1)",
    "java\nscript:alert(1)",
    "data:text/html,<script>alert(1)</script>",
    "vbscript:msgbox",
    "file:///etc/passwd",
    "//evil.example/path",
    "/relative/path",
    "not a url",
    "",
  ])("refuses %j", (url) => {
    expect(safeHttpUrl(url)).toBeNull();
  });
});

describe("filterRows", () => {
  const rows = [{ name: "orders" }, { name: "orders-dlq" }, { name: "notifications" }];

  it("matches any part of a field, ignoring case and spaces around the text", () => {
    expect(filterRows(rows, "  DLQ ", (r) => [r.name])).toEqual([{ name: "orders-dlq" }]);
  });
  it("returns every row for an empty filter", () => {
    expect(filterRows(rows, " ", (r) => [r.name])).toEqual(rows);
  });
  it("returns nothing when nothing matches", () => {
    expect(filterRows(rows, "zzz", (r) => [r.name])).toEqual([]);
  });
});
