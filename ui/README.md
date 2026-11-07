# NexusStack dashboard

The web dashboard described in the [dashboard spec](../docs/DASHBOARD.md): React, TypeScript in strict mode, Vite, Tailwind, TanStack Query and Radix.

**Status:** all nine screens are built, but the server has endpoints for only one part of one screen. Everything else shows **example data**, and the dashboard labels it that way on every screen. Nothing is embedded in the `nexus` binary yet.

## What's real and what's example data

| Data                                                                                                       | Source                                                                                                                    |
| ---------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------- |
| Server health, readiness and API coverage on the Overview screen                                           | **Real** in a live build, from `GET /health`, `GET /ready` and `GET /api/v1/status`. Example data otherwise               |
| Everything else: S3, DynamoDB, SQS, Lambda, traces, logs, snapshots, security, search and the activity log | **Example data** from the mock in `src/api/mock.ts`, matching the approved design. Changes you make last until you reload |

All data access goes through one typed interface, `DashboardApi` in `src/api/types.ts`. Screens never call `fetch`. There are two implementations:

- `src/api/admin.ts` is the real admin API client. It checks the shape of every response, and it never sends a token: the spec has the browser hold an HttpOnly session cookie instead.
- `src/api/mock.ts` serves example data from memory and marks it as `source: "example"`.

## Develop

You need Node 24, and Go to run the live end-to-end tests.

```sh
npm ci
npm run dev            # Example data, at http://127.0.0.1:5173
```

To see real server status, start NexusStack and build the live variant. Sign-in isn't built on the server yet, so the development proxy in `vite.config.ts` adds the admin token to `/api/` requests itself. The token stays in the Node process, and the browser never sees it.

```sh
nexus up
VITE_NEXUS_API=live NEXUS_ADMIN_TOKEN_FILE=~/.nexusstack/data/admin-token npm run dev
```

| Command             | What it does                                                                                                          |
| ------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `npm test`          | Unit and component tests, failing below 100% lines, branches, functions or statements                                 |
| `npm run e2e`       | Builds three variants, then runs Playwright with axe in both themes against the production build under the strict CSP |
| `npm run lint`      | ESLint, including the security rules below                                                                            |
| `npm run typecheck` | TypeScript                                                                                                            |
| `npm run format`    | Prettier                                                                                                              |
| `npm run licenses`  | Fails on a dependency license outside the allowed list                                                                |
| `npm run build`     | The production build, in `dist/`                                                                                      |

CI runs all of these in [ui.yml](../.github/workflows/ui.yml), plus `npm audit`.

## Security

The dashboard displays data that attackers can control, so it follows the spec's rendering rules:

- Stored data renders as text through React. Lint fails on `dangerouslySetInnerHTML`, `innerHTML`, `outerHTML`, `insertAdjacentHTML`, `document.write`, `eval`, `new Function`, string timers, `javascript:` URLs, `srcdoc`, inline `style` props and hard-coded colors. `src/lint.test.ts` proves each rule fires.
- Stored HTML and SVG appear only as source text. Links built from stored data must be absolute `http` or `https` URLs, and anything else shows as text.
- The production build has no inline scripts or styles, so it runs under the spec's CSP, including `require-trusted-types-for 'script'`. Fonts are bundled and nothing loads from another origin.
- The only thing stored in the browser is the theme choice.

The end-to-end tests serve the build with the headers in `security-headers.ts`. A hostile build (`vite build --mode hostile`) seeds script payloads into stored objects, queue messages, table items, logs, traces and the activity log, and the tests check that none of them runs, no dangerous element or event handler appears, and the CSP reports no violation. A control test injects scripts and styles on purpose and confirms the CSP blocks them, so a clean run means something. The production build doesn't contain the hostile data.

## What the backend needs to provide

1. **Serve the dashboard.** Embed `ui/dist` with `embed.FS` and serve it from the admin API's origin, so `connect-src 'self'` covers the API. Send the headers in `security-headers.ts` on every response, and `Content-Disposition: attachment` with `nosniff` on downloads.
2. **Sign-in and sessions,** as in the spec: `nexus ui` prints a single-use code that expires in 60 seconds, the server exchanges it for an `HttpOnly`, `SameSite=Strict` cookie (`Secure` over TLS), and redirects to a clean URL. The admin API must then accept that session cookie, not only the bearer token. Until then a browser gets `401` from `/api/v1/status`, and the dashboard says sign-in isn't built.
3. **Request checks.** State-changing requests need a valid session, a matching `Origin` and a custom header. The client will send the header once its name is agreed.
4. **An OpenAPI spec** for the admin API, so the client in `src/api` can be generated instead of written by hand.
5. **Endpoints for each screen.** Each method of `ResourceApi` in `src/api/types.ts` needs one, returning only the fields that type lists. Lists need pagination.

| Screen             | Endpoints                                                                                                                                                                                                                                |
| ------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Overview           | Services with state, resource counts and requests in the last hour; storage used and limit; alerts such as dead-letter queues with messages                                                                                              |
| Top bar and search | Region and account ID; every resource's name and kind                                                                                                                                                                                    |
| S3                 | Buckets; objects in a bucket; object metadata and a size-capped text preview, with the server deciding what's binary; upload; download as an attachment; delete                                                                          |
| DynamoDB           | Tables with keys, indexes, streams and TTL; items, scanned or queried by partition key; create an item only if its key is new; replace an item. Attribute values arrive as display strings today, so typed values need a small UI change |
| SQS                | Queues with waiting and in-flight counts, type, and dead-letter details; a peek at waiting messages that doesn't change their visibility or receive count; send; purge                                                                   |
| Lambda             | Functions with runtime, warm containers and runs in the last hour; recent runs with duration, warm or cold start, and result                                                                                                             |
| Traces             | The latest trace, or one by ID, with its spans                                                                                                                                                                                           |
| Logs               | Entries filtered by level and service, with credentials already removed                                                                                                                                                                  |
| Snapshots          | List, save and restore                                                                                                                                                                                                                   |
| Security           | Protection settings and IAM audit results; the activity log, which the server must write for every change made through the dashboard                                                                                                     |

## Not done yet

- **Embedding in the Go binary.** Planned separately.
- **Visual screenshot comparison** from the testing strategy. Screenshots differ between macOS and the Linux CI machines, so this needs baselines generated in CI.
- **Mutation testing** of the TypeScript with Stryker, which the testing strategy lists.
- **Theme before first paint.** A saved theme is applied when the app's script runs, before React renders. A page that loads slowly could briefly show the system theme first. Fixing that without an inline script needs a small blocking script file served by the binary.
