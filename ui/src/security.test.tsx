// Stored data is attacker-controlled. These render every screen with script payloads in the
// data and check that each one stays text. The end-to-end tests repeat this in a real
// browser under the production CSP.
import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { hostileSeed, payloads } from "./api/hostileData.ts";
import { createMockApi } from "./api/mock.ts";
import { routes } from "./routes.ts";
import { now, renderApp } from "./test/render.tsx";

declare global {
  interface Window {
    __nexusXss?: unknown;
  }
}

function expectInert() {
  const body = document.body;
  expect(
    body.querySelectorAll("script, iframe, frame, object, embed, img, image, foreignObject, style, link, base, form[action]"),
  ).toHaveLength(0);
  for (const el of body.querySelectorAll("*")) {
    for (const attr of el.getAttributeNames()) expect(attr, `${el.tagName} has ${attr}`).not.toMatch(/^on/i);
  }
  for (const a of body.querySelectorAll("a")) expect(a.getAttribute("href")).toMatch(/^(#\/|https?:\/\/)/);
  expect(window.__nexusXss).toBeUndefined();
}

const hostile = () => createMockApi(hostileSeed(now));

describe("hostile stored data", () => {
  it.each(routes.map((r) => [r.label, r.id] as const))("stays inert on %s", async (_label, id) => {
    renderApp(`#/${id}`, hostile());
    await screen.findByRole("heading", { level: 1 });
    await screen.findAllByText(/./);
    expectInert();
  });

  it("shows a hostile file name, preview and redirect as text", async () => {
    const { user } = renderApp("#/s3", hostile());
    const row = await screen.findByRole("button", { name: /^attack\/<img/ });
    await user.click(row);
    const details = screen.getByRole("region", { name: "File details" });
    expect(within(details).getByText(`attack/${payloads.img}.html`)).toBeInTheDocument();
    expect(within(details).getByText(payloads.link)).toBeInTheDocument();
    expect(within(details).getByText(/Not a link/)).toBeInTheDocument();
    expect(within(details).getByLabelText(/^Contents of attack/).textContent).toContain(payloads.script);

    await user.click(screen.getByRole("button", { name: /^attack\/image\.svg/ }));
    expect(within(details).getByText(payloads.dataLink)).toBeInTheDocument();
    expect(within(details).getByLabelText(/^Contents of attack\/image\.svg/).textContent).toBe(payloads.svg);
    expectInert();
  });

  it("shows hostile table items as text, in the list and the editor", async () => {
    const { user } = renderApp("#/dynamodb", hostile());
    await user.click(await screen.findByRole("button", { name: new RegExp(`^${payloads.img.slice(0, 8)}`) }));
    expect(screen.getByRole("textbox", { name: "orderId (key)" })).toHaveValue(payloads.script);
    expect(screen.getAllByText(payloads.template).length).toBeGreaterThan(0);
    expectInert();
  });

  it("shows hostile queue messages, logs, spans and activity as text", async () => {
    const { user } = renderApp("#/sqs/orders-dlq", hostile());
    expect(await screen.findByText(payloads.svg)).toBeInTheDocument();
    expect(screen.getByText(payloads.script)).toBeInTheDocument();
    expectInert();

    await user.click(screen.getByRole("link", { name: /Logs/ }));
    expect(await screen.findByText(payloads.script)).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: payloads.img })).toBeInTheDocument();
    expectInert();

    await user.click(screen.getByRole("link", { name: /Traces/ }));
    expect(await screen.findByText(payloads.script)).toBeInTheDocument();
    expectInert();

    await user.click(screen.getByRole("link", { name: /Security/ }));
    expect(await screen.findByText(payloads.script)).toBeInTheDocument();
    expectInert();
  });

  it("shows hostile resource names in search results as text", async () => {
    const { user } = renderApp("#/", hostile());
    await user.type(screen.getByRole("searchbox", { name: "Search resources" }), "<img");
    expect(await screen.findByText(payloads.img)).toBeInTheDocument();
    expectInert();
  });
});
