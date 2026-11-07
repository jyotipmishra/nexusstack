// TEST DATA ONLY. Example data with script payloads stored wherever the dashboard shows
// stored data. Only the "hostile" build mode uses it (see index.ts), and the end-to-end
// security tests check that none of it executes. Any payload that runs sets
// window.__nexusXss.
import { exampleSeed, type MockState } from "./mockData.ts";

export const payloads = {
  script: "<script>window.__nexusXss='script'</script>",
  img: `<img src=x onerror="window.__nexusXss='img'">`,
  svg: `<svg xmlns="http://www.w3.org/2000/svg" onload="window.__nexusXss='svg'"><script>window.__nexusXss='svg-script'</script></svg>`,
  iframe: `"><iframe srcdoc="<script>parent.__nexusXss='iframe'</script>"></iframe>`,
  template: "{{constructor.constructor('window.__nexusXss=\"template\"')()}}",
  // eslint-disable-next-line no-script-url -- A hostile payload. The tests prove it never becomes a link.
  link: "javascript:window.__nexusXss='link'",
  dataLink: "data:text/html,<script>window.__nexusXss='data'</script>",
} as const;

export function hostileSeed(now: Date): MockState {
  const seed = exampleSeed(now);
  const at = now.toISOString();

  seed.buckets["invoices-dev"]!.unshift(
    {
      key: `attack/${payloads.img}.html`,
      sizeBytes: 900,
      lastModified: at,
      contentType: "text/html",
      etag: "0badc0ffee00",
      encryption: "SSE-S3",
      previewText: `<!doctype html>\n${payloads.script}\n${payloads.iframe}`,
      redirect: payloads.link,
    },
    {
      key: "attack/image.svg",
      sizeBytes: 300,
      lastModified: at,
      contentType: "image/svg+xml",
      etag: "0badc0ffee01",
      encryption: "SSE-S3",
      previewText: payloads.svg,
      redirect: payloads.dataLink,
    },
  );

  seed.tables[0]!.items.unshift({
    customerId: payloads.img,
    orderId: payloads.script,
    status: payloads.template,
    total: payloads.iframe,
  });

  seed.queues[1]!.messages.unshift({ id: "m-attack-1", sentAt: at, receiveCount: 5, body: payloads.script });
  seed.queues[1]!.messages.unshift({ id: "m-attack-2", sentAt: at, receiveCount: 5, body: payloads.svg });

  seed.logs.unshift(
    { id: "l-attack-1", at, level: "Error", service: payloads.img, message: payloads.script },
    { id: "l-attack-2", at, level: "Warn", service: "Lambda", message: `${payloads.iframe} ${payloads.template}` },
  );

  seed.trace.spans.push({ id: "s-attack", service: payloads.img, operation: payloads.script, startMs: 70, durationMs: 4, depth: 2 });
  seed.functions.push({ name: payloads.img, runtime: payloads.script, warm: 0, runsLastHour: 0 });
  seed.snapshots.push({ name: payloads.img, savedAt: at, sizeBytes: 1 });
  seed.activity.push({ id: "a-attack", at, action: payloads.script, actor: payloads.img });

  return seed;
}
