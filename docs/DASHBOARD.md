# Dashboard Design Spec

**Status:** Draft for review
**Interactive design:** [NexusStack Dashboard Design](https://claude.ai/artifact/Y6CgtYUQfTjhQhcP78fhUE)

## Goals

- Comfortable for long working sessions in either theme
- Any resource reachable in two clicks or one search
- Clear status at a glance, with nothing important conveyed by color alone
- Safe to use even when stored data is malicious

## Themes

The initial release supports two themes: light (white and blue) and dark (dark and green). The dashboard follows the operating system's setting until the user chooses one, then remembers that choice in the browser. All colors come from design tokens, so components never contain hard-coded values.

| Token | Light | Dark | Use |
|---|---|---|---|
| `--bg` | `#f6f9fc` | `#121a17` | Page background |
| `--panel` | `#ffffff` | `#18221e` | Panels, sidebar |
| `--raised` | `#eef3f9` | `#202c27` | Hover, tags |
| `--line` | `#dde6ef` | `#2c3a34` | Borders |
| `--line-strong` | `#7d8ea3` | `#66796f` | Borders of form fields, which need 3:1 contrast |
| `--fg` | `#1b2a3d` | `#dce7e1` | Main text |
| `--muted` | `#566579` | `#9dafa6` | Secondary text |
| `--accent` | `#1f6bc4` | `#70c59a` | Primary actions, focus ring |
| `--on-accent` | `#ffffff` | `#0e1814` | Text on primary actions |
| `--accent-soft` | `#e6f0fb` | `#20392d` | Selected items |
| `--accent-fg` | `#17569f` | `#93d8b4` | Links and selected labels |
| `--good` | `#1a7349` | `#8ad4ac` | Healthy |
| `--good-soft` | `#e4f4ec` | `#1e3529` | Background of healthy status |
| `--warn` | `#8a5a08` | `#e2bb6f` | Needs attention |
| `--warn-soft` | `#fbf1dd` | `#362d1b` | Background of warnings |
| `--crit` | `#b23434` | `#ee9a9a` | Errors, destructive actions |
| `--crit-soft` | `#fbe9e9` | `#3b2323` | Background of errors |
| `--bar` | `#7fb0e6` | `#5ea988` | Trace timeline bars |
| `--bar-alt` | `#a9bdd3` | `#55695f` | Trace bars for function steps |

**Comfort choices:**

- The dark theme uses a green-tinted charcoal and off-white text instead of pure black and white, which reduces harsh contrast.
- The green and blue accents are muted, and appear only on actions and selection.
- Status always pairs a shape with a word. The green accent can't be mistaken for "healthy", and color-blind users lose nothing.

Text must meet WCAG 2.1 AA contrast (4.5:1) in both themes, and form field borders and the focus ring must meet 3:1. CI checks this twice: a unit test measures every token pair the components use, and axe checks each screen in both themes. All the values above pass. The tokens live in `ui/src/styles/tokens.css`, and a test fails if this table and that file disagree.

## Layout

```
+-----------+--------------------------------------------------+
| Sidebar   | Search | Region and account | Light/Dark         |
|           +--------------------------------------------------+
| Home      | Page title                       Primary action  |
| Services  | Summary                                          |
| Observe   | Main content: list, details, or both             |
| Manage    |                                                  |
+-----------+--------------------------------------------------+
```

The sidebar stacks above the content on narrow screens, and wide lists scroll inside their own panel.

| Screen | What you can do |
|---|---|
| Overview | See service health, resource counts and anything needing attention |
| S3 | Browse buckets, filter, inspect, upload, download and delete files |
| DynamoDB | Browse, query, add and edit items |
| SQS | Inspect queues, send test messages and purge |
| Lambda | See functions, warm containers and recent runs |
| Traces | Follow one request through every service |
| Logs | Filter logs by level and service |
| Snapshots | Save and restore environments |
| Security | Review protection status, IAM audit results and the activity log |

**Interaction rules:**

- Every list has a filter and an empty state that says what to do next.
- Destructive actions state what will be lost. The most serious ones, such as purging a queue, require typing the resource's name.
- Every change made in the dashboard appears in the activity log.
- Everything is reachable by keyboard, with a visible focus ring.

## Technology

| Choice | Decision | Reason |
|---|---|---|
| Framework | React with TypeScript | As specified; strict types catch bad API data early |
| Build | Vite | Output is embedded in the Go binary with `embed.FS` |
| Styling | Tailwind, mapped to the tokens above | Compiles to a static stylesheet, so no inline style exception is needed |
| Data | TanStack Query | Caching, retries and refresh with little custom code |
| API client | Generated from the admin API's OpenAPI spec | The client and server can't drift apart. Until that spec exists, `ui/src/api` is written by hand and checks every response's shape |
| Components | Radix UI primitives | Tested keyboard and screen reader behavior |
| Charts and fonts | Bundled in the binary | The dashboard works offline and calls nothing external |

## Security

The biggest risk is specific to this product: **the dashboard displays untrusted data.** Object contents, queue messages, table items and logs can all contain attacker-controlled text, including from the code under test. A cross-site scripting bug here could reach the admin API.

### Rendering rules

- Render all stored data as plain text through React's normal escaping.
- Ban `dangerouslySetInnerHTML`, `eval` and `innerHTML` with a lint rule that fails CI.
- Never display stored HTML or SVG as a live page or an inline image. Show its source as text.
- Serve downloads with `Content-Disposition: attachment` and `X-Content-Type-Options: nosniff`.
- Allow only `http` and `https` in any link built from stored data.

### Browser protections

Sent on every dashboard response:

```
Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self';
  img-src 'self'; font-src 'self'; connect-src 'self'; base-uri 'none';
  form-action 'self'; frame-ancestors 'none'; require-trusted-types-for 'script'
X-Content-Type-Options: nosniff
Referrer-Policy: no-referrer
Cross-Origin-Opener-Policy: same-origin
Cross-Origin-Resource-Policy: same-origin
```

### Sign-in and sessions

1. `nexus ui` prints a link containing a random, single-use code that expires after 60 seconds.
2. The server exchanges the code for a session cookie, then redirects to a clean URL so the code leaves the address bar and history.
3. The cookie is `HttpOnly` and `SameSite=Strict`, and also `Secure` when served over TLS. Sessions expire when idle.
4. JavaScript never sees a token, and nothing sensitive goes into `localStorage`. Only the theme choice is stored there.

### Server checks

- Every state-changing request needs a valid session, a matching `Origin` and a custom header.
- The `Host` header must be on the allowlist, which blocks DNS rebinding.
- The admin API has its own port, is rate limited, and returns only the fields the screen needs.
- Secret values, such as Secrets Manager entries, stay hidden until the user clicks to reveal them, and each reveal is logged.

### Supply chain

- Commit the lockfile and install with `npm ci`.
- Keep dependencies few, and run dependency and license checks in CI.
- Load nothing from a CDN, because all assets are embedded in the signed binary.

### Enterprise additions

SSO and role-based access (viewer, operator, admin) belong to the enterprise control plane. The local single-user dashboard treats its one signed-in user as admin.

### Security tests in CI

- End-to-end tests store script payloads in S3 objects, queue messages, table items and logs, then confirm nothing executes.
- Tests confirm the CSP header is present and that no violations occur during a full UI run.
- Tests confirm that requests with the wrong `Origin` or `Host`, or without a session, are rejected.
