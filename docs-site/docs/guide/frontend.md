---
title: Frontend application
description: The React SPA — routes, features, development commands, telemetry and testing.
---

# Frontend application

The frontend is a single-page application built with **React 19**, **React
Router**, **TypeScript**, **Vite** and **Tailwind CSS 4**, managed with **Bun**.
Caddy serves the production build and proxies `/api/*` to the backend, so the
browser sees one origin and no CORS.

## Stack

| Concern | Choice |
| --- | --- |
| Framework | React 19 with the React Compiler |
| Routing | React Router (data router, lazy routes) |
| Build | Vite with Rolldown |
| Styling | Tailwind CSS 4, shadcn/ui conventions |
| Components | Radix/Base UI primitives, Lucide icons |
| Editor | CodeMirror 6, with language modes for the supported languages |
| Validation | Zod, React Hook Form |
| Markdown/HTML | `marked` and DOMPurify (sanitized disclaimers) |
| Telemetry | OpenTelemetry Web SDK (fetch instrumentation, opt-in at build time) |
| Tests | Bun test, Playwright for the telemetry e2e test |
| Package manager | Bun |

## Routes

| Path | Access | Purpose |
| --- | --- | --- |
| `/login` | public | sign in; `?mode=signup` shows registration |
| `/signup` | public | redirects to `/login?mode=signup` |
| `/verify-email` | public | consumes the email verification link |
| `/forgot-password` | public | requests a password recovery link |
| `/reset-password` | public | consumes the recovery link and sets a new password |
| `/` | signed in | dashboard of pending open exercises and classes |
| `/exercises` | signed in | pending and completed exercises across the caller's classes |
| `/exercises/:exerciseId/submit` | signed in | full-width submission workspace with editor |
| `/classes` | signed in | the caller's classes |
| `/classes/:offeringId` | signed in | class detail and exercise progress |
| `/profile` | signed in | name, email, institutional id, editor preference |
| `/professor` | professor/admin | classes the caller owns or teaches |
| `/professor/class/:offeringId` | professor/admin | class authoring and membership |
| `/professor/exercise/:exerciseId` | professor/admin | exercise, test cases and files |
| `/admin` | admin | admin dashboard and role preview |
| `/admin/users` | admin | user search and management |
| `/admin/courses` | admin | all classes, ownership transfer |
| `/admin/file-types` | admin | extension catalog |
| `/admin/settings` | admin | contact email and disclaimer |

Route access is enforced twice: the UI hides routes by role, and every API
endpoint enforces its own authorization. Hiding a link is not a security
control.

The interface strings are in Brazilian Portuguese. The role guides show the
on-screen labels with an English translation. The HTML `lang` is `pt-BR`; the
documentation site is in English.

## User-facing features

- **Dashboard** — classes and exercises currently open for the signed-in user,
  with deadline and submission status.
- **Submission workspace** — a resizable editor/output layout, language-aware
  syntax highlighting, local drafts, and restore-from-previous-submission. The
  live SSE stream drives per-case results as they arrive, while a WebSocket pushes
  the generated-file listing and upload states without polling.
- **Submission history** — the last 50 submissions for an exercise, with score
  and status, source download and generated files when available.
- **Class pages** — exercises, deadlines, staff, member list for owners,
  progress for students, and the class bulletin board.
- **Professor authoring** — create and edit exercises, test cases, attached
  files and compilation files, assign monitors and co-professors, batch-import
  test cases and reuse a class archive.
- **Gradebook** — best score per student and exercise, class statistics and a
  CSV export.
- **Class tools** — export the class, download the latest submissions and
  recompile.
- **Admin panel** — account search and role management, class management,
  ownership transfer, file type catalog, platform settings and role preview.
- **Bulletin board** — staff publish announcements; students comment and reply,
  and the recipients of each notification are described in the
  [professor guide](professor-guide.md#bulletin-board-mural).
- **Theming** — light/dark mode preference.
- **Verification flow** — when login fails because the email is unconfirmed,
  resend the verification link directly from the login card and land on a
  dedicated `/verify-email` page.
- **Password recovery** — request a recovery link from `/forgot-password` and
  choose a new password on `/reset-password`.

## Design language

The interface is deliberately quiet: content sits on the page instead of a stack
of framed boxes. Cards are useful, but only for the objects that stand on their
own.

- A page or a tab is a `Section` — a heading, an optional description and action,
  then the content, with no border or background.
- A `Card` is for a discrete object: an exercise in a list, a class card, a
  dialog, a callout. Never put a card inside another card.
- A page never wraps its whole body in a card, and a tab panel never adds one on
  top of the tab strip.
- Metrics are a `StatStrip`: one band with a rule and plain columns, not a card
  per number.
- A set of equally weighted actions is a `List` of `ListRow`s — title,
  description and the control on the right — not a grid of tiles.
- A table is its own card: the `Table` primitive renders the scroll region on a
  card surface (a dialog passes `variant="plain"`). Lists and forms sit directly
  under their section heading; empty states are placeholders, not cards.
- A section spaces its content (`Section` defaults to `space-y-4`).
- Labels are micro-labels: small, uppercase and muted (`Field`, `FieldRow`,
  table headers and the stat strip share that voice), so a field list never
  reads as a stack of headings.
- Type scale: page title 24px, section 18px, sub-section 16px, body 14px.
- Long methodological explanations are a `Hint` disclosure, closed by default,
  not a banner above the content.

The primitives live in `src/components/app/` (`Section`, `StatStrip`, `List`,
`Field`, `Hint`),
and the rules are repeated in
[`frontend/README.md`](https://github.com/reisaraujo-miguel/runcodes/blob/main/frontend/README.md).

## Development

### Prerequisites

- [Bun](https://bun.sh/) (recommended) or Node.js 18+.
- The backend and (for submissions) the judge running locally. The easiest path
  is `podman compose up -d database seaweed redis smtp4dev` (or `docker compose
  up -d database seaweed redis smtp4dev`) plus the backend and judge; see
  [Getting started](../guide/getting-started.md).

### Commands

```bash
cd frontend
bun install
bun run dev        # Vite dev server on http://localhost:5173
bun run build      # type-check and production build
bun run preview    # preview the production build
bun run lint       # Oxlint
bun run format     # format with Oxfmt
bun run format:check # check formatting without writing
bun test           # unit tests
```

`bun install` also enables the repository's Git hooks (`.githooks/`). The
`pre-commit` hook runs `bun run check-svg` and refuses a commit when a source SVG
is not optimized; fix it with `bun run optimize-svg`. To enable the hooks
without installing dependencies:

```bash
git config core.hooksPath .githooks
```

### Local environment

Copy `frontend/.env.example` to `frontend/.env`. The important settings:

| Variable | Default in dev | Meaning |
| --- | --- | --- |
| `VITE_API_ENDPOINT` | `http://localhost:8443` | absolute API origin for the Vite dev server |
| `VITE_CONTACT_EMAIL` | `contact@example.com` | fallback until the public settings request answers |
| `VITE_CONTACT_DISCLAIMER_HTML` | example HTML | fallback disclaimer |
| `VITE_OTEL_ENABLED` | `true` in the example | enable browser tracing |
| `VITE_OTEL_EXPORTER_OTLP_ENDPOINT` | `http://localhost:4318` | browser-reachable collector URL |
| `VITE_OTEL_SERVICE_NAME` | `runcodes-frontend` | browser `service.name` |
| `VITE_OTEL_TRACES_SAMPLER_ARG` | `1.0` | sampling ratio |
| `VITE_DEPLOYMENT_ENVIRONMENT` | `development` | deployment environment attribute |

The Compose build sets `VITE_API_ENDPOINT` empty, so the SPA uses relative
`/api` paths through Caddy. The four-machine image sets
`VITE_OTEL_EXPORTER_OTLP_ENDPOINT=/otel`, so browser traces go to the
same-origin edge route and no hostname is baked into the image.

## Telemetry

Browser tracing is **build-time opt-in**. When `VITE_OTEL_ENABLED=true`, the
SPA lazy-loads the OpenTelemetry Web SDK; otherwise it is a no-op.

The browser fetch instrumentation creates a span for every API call and
injects the W3C `traceparent` header. The backend continues the trace, so one trace can contain
the browser fetch, the API request, the judge work and the database/S3 calls. The
collector must allow the SPA's origin in its OTLP HTTP CORS configuration
(`http://localhost:8080` and `http://localhost:5173` by default).

The browser test loads the SPA, issues a fetch, extracts the injected
`traceparent`, and waits for the same trace to appear in Tempo with both
`runcodes-frontend` and `runcodes-backend` spans:

```bash
# first run only
bun run test:e2e:install

# with the observability stack running
cd ..
make observability-browser-smoke-test
```

It runs headless Chromium and keeps a trace and screenshot on failure. Set
`PLAYWRIGHT_BROWSERS_PATH` if browsers live outside the default cache.

## Production image

The Dockerfile builds the SPA with Bun/Vite and serves it with Caddy. Caddy:

- serves the static bundle and falls back to `index.html` for client-side routes;
- proxies `/api/*` to `BACKEND_UPSTREAM` (`http://backend:8443`);
- optionally enables automatic HTTPS when `RUNCODES_DOMAIN` is a hostname;
- serves HTTP/3 (QUIC over UDP) on the HTTPS port when TLS is enabled, and
  advertises it with `Alt-Svc`; the deployment must publish the UDP port;
- proxies `/otel/v1/traces` to the collector in the four-machine deployment.

The image contains no deployment-specific API URL. The same image works for
Compose, the Ansible deployment and a local preview.

The runtime stage is `scratch`: it carries the Caddy binary, the built SPA, the
CA bundle, the Caddyfile and the writable `/data`, `/config` and `/tmp`
directories, but no shell, package manager or libc. Use the Caddy logs and
host-side inspection instead of a shell session in the container. Caddy runs as
a non-root user and binds 80/443 (and the HTTP/3 UDP socket) through
`CAP_NET_BIND_SERVICE` on the binary.

## Repository layout

```text
frontend/
├── src/
│   ├── assets/              logo, SVG icons
│   ├── components/          app shell, editor, submission, admin, UI primitives
│   ├── hooks/               auth, drafts, layout, theme, platform settings
│   ├── lib/                 API client, telemetry, formatting, roles, deadlines
│   ├── routes/              login, verify-email, forgot/reset-password, home,
│   │                        exercises, classes, professor, admin, profile
│   ├── App.tsx              root layout and providers
│   └── routes.ts            route table
├── e2e/                     Playwright telemetry test
├── public/                  static assets
├── Caddyfile
└── Dockerfile
```

## Related pages

- [Student guide](./student-guide.md)
- [Professor guide](./professor-guide.md)
- [Administrator guide](../administration/index.md)
- [API reference](../api/index.md)
- [Local observability stack](../observability/local.md)
- [Configuration: frontend](../reference/configuration.md#frontend)
