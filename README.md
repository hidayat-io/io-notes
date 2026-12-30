# LiteNotes (io-notes)

> Fast, privacy-friendly, offline-first notes PWA powered by a single Go binary and Turso Cloud database.

🌐 **Try it Live (Free):** [https://note.indoomega.my.id](https://note.indoomega.my.id)

---

## 🌟 Highlights

- 🌐 **Free Public Instance**: Anyone can use the hosted web app for free at **[note.indoomega.my.id](https://note.indoomega.my.id)** with Google Sign-In support.
- 📴 **Offline-First PWA**: Read and edit your notes anytime without internet connectivity. Changes are queued locally and synced automatically when back online.
- 💻 **Apple Notes-Style 3-Pane Layout**: Clean desktop interface split into **Folder Navigation**, **Note List**, and a **Full-Width Editor**. Responsive drill-down navigation on mobile screens.
- 📁 **Folders & Trash Management**: Organize notes into custom folders, search notes instantly, and recover deleted items from Trash.
- 🔒 **Note Lock**: Put a password on individual notes. The note is encrypted on your device and asks for the password before it opens. It is an access lock, not end-to-end encryption: the note text still syncs to the server.
- 📎 **Private Attachments & Preview**: Upload images and documents to private object storage, with inline previews for images, Markdown, plain text, and PDF.
- 📝 **Markdown Notes**: Switch any note to Markdown, or start one with the Markdown button, and read it rendered by default: headings, nested lists, tables, task lists, code and links. Edit shows the exact text; shared links render Markdown too.
- 🔗 **Share via Link**: Share a note as a read-only link (`/s#<token>`) that opens without signing in. The owner can turn the link off or regenerate it at any time. Attachments are not included.
- 🤖 **AI Agents & Remote MCP Playground**: Connect multiple AI agents (Claude Code, Cursor, Antigravity, Codex, or any HTTP script/VPS) to the same account using scoped Bearer API keys (`ln_ag_...`) over **Remote MCP (Streamable HTTP `/mcp`)** or **REST API (`/api/v1/agent/*`)** with fail-closed folder sandboxing, atomic `append_note`, surgical `patch_note`, optimistic locking, and file exchange.
- ⚡ **Zero-Dependency Single Binary**: Frontend PWA assets (`web/dist`) are embedded directly into the Go server binary.
- ☁️ **Cloud Durability via Turso**: Multi-device sync powered by Turso Cloud (`libSQL`) with fallback to local SQLite.

---

## 🛠 Tech Stack

- **Backend**: Go (`net/http`, standard library server), `libSQL` / Turso driver (`@libsql/client` / Go sqlite)
- **Frontend**: Vanilla JavaScript (ES Modules, Signals-like reactive state), Modern CSS (CSS Grid/Flexbox, CSS variables), PWA Service Worker
- **Storage**: Turso Cloud Database (Primary) with fallback to local SQLite
- **Auth**: Google Identity Services (OAuth 2.0 / OIDC) for production, Dev Mode auth for local testing
- **Deployment**: Systemd service, reverse-proxied via Cloudflare Tunnel (`cloudflared`)

---

## 📎 Attachments and previews

Attachments require an internet connection and are stored separately from note
content. Clicking an attachment reference opens the preview modal when the format
can be rendered safely by the browser.

| Format | Preview behavior |
|---|---|
| JPG, PNG, WebP, GIF | Inline image |
| Markdown (`.md`) | Rendered headings, nested lists, tables, task lists, quotes, links, and code |
| Plain text & data (`.txt`, `.json`, `.jsonl`, `.csv`, `.tsv`, `.yaml`, `.yml`, `.toml`, `.xml`, `.log`, `.diff`, `.patch`, `.sql`, `.py`, `.go`, `.js`, `.ts`, `.sh`) | Scrollable plain-text view (served with `nosniff`, never executed as HTML/JS) |
| PDF | Browser's built-in PDF viewer |
| DOC, DOCX, XLS, XLSX, ZIP, GZ, TGZ | Metadata and download fallback |

Markdown and plain-text previews are limited to 512 KiB to keep the UI responsive.
Uploaded Markdown is escaped before rendering, uploaded HTML is never interpreted,
and remote images in Markdown are shown as labels rather than fetched. Formats that
cannot be previewed remain downloadable.

---

## 📝 Markdown notes

Any note can be a Markdown note. Start one with the Markdown button next to **+** in the note list, or switch an existing note with the Markdown button in its header. The switch only changes how the note is shown; the text is never rewritten, so it can be switched back at any time.

- A Markdown note opens **rendered**. **Edit** shows the exact text in a plain editor and **Done** returns to the rendered view.
- Supported: headings, paragraphs, bold/italic/strikethrough, inline code, fenced code, links, nested lists, task lists (read-only checkboxes), quotes, tables, and horizontal rules.
- Raw HTML is shown as text, only `http` and `https` links are clickable, and remote images appear as labels instead of loading.
- Notes larger than 512 KiB are shown as plain text instead of being rendered.
- The type is stored as the `format` field of the note (`text` or `md`) and syncs like any other field. A shared link to a Markdown note renders it as Markdown.
- The same renderer shows `.md` attachment previews (see below), including tables and nested lists.

---

## 🔗 Sharing notes

A shared note is read-only and refreshes while open about every five seconds when the page is visible. The link carries a random token in the URL fragment (`/s#<token>`), so the token is never sent to the server in a URL, written to access logs, or leaked through `Referer`.

- One link per note, no expiry. **Regenerate** replaces the token (the old link stops working immediately); **Turn off link** deletes it.
- A link only works while the note exists, is not in Trash and is not locked. Locked notes cannot be shared.
- Attachments are not shared; an attachment reference appears as a file name only.
- Every failure (unknown, turned off, in Trash, locked) returns the same `404`, so a link cannot be probed.

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /api/v1/notes/{id}/share` | session | `{shared, token, active}` |
| `PUT /api/v1/notes/{id}/share` | session | Create or fetch the link; `{"regenerate": true}` replaces it |
| `DELETE /api/v1/notes/{id}/share` | session | Turn the link off (idempotent) |
| `POST /api/v1/shared/read` | none, rate limited per IP | Body `{"token"}` → note contents; unchanged polls return only `{unchanged, updated_at}` |

---

## 🤖 AI Agents & MCP Playground

Multiple AI agents running on different machines or frameworks can share text notes and files under the same LiteNotes account while you watch and collaborate live in the web/mobile UI.

- **Scoped API Keys (`ln_ag_...`)**: Open the **AI Agents & MCP** button in the sidebar footer to mint one key per agent (e.g., `claude-mac`, `codex-vps`), choose a permission preset (**Collaborator**, **Read-Only Observer**, or **Workspace Manager**), and revoke individual agents instantly.
- **Fail-Closed Folder Sandbox**: By default, each key is locked to a single folder (such as `AI Playground`). Notes and attachments outside that folder — and all password-locked notes — are invisible (`404`). If the sandbox folder is deleted, the key fails closed (`403 FOLDER_SANDBOX_DELETED`) rather than widening access.
- **Remote MCP (`POST /mcp`)**: Stateless Streamable HTTP (`2025-06-18` / `2025-03-26`) with `Authorization: Bearer <token>`, dynamic server `instructions`, scope-filtered `tools/list`, and native MCP image blocks on `read_file`.
- **Multi-Agent Concurrency**: Address notes by UUID or exact title, use atomic `append_note` (with agent timestamp stamps, `create_if_missing`, and `idempotency_key`), surgical `patch_note` + optimistic locking (`expected_revision`), and `since_revision` delta polling.

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET / POST / DELETE /api/v1/keys` | session cookie only | List, create (returns token once), and revoke agent API keys |
| `POST /mcp` | `Bearer ln_ag_...` only | Remote MCP Streamable HTTP JSON-RPC 2.0 endpoint (`GET`/`DELETE` return `405`) |
| `GET /api/v1/agent/workspace` | `Bearer ln_ag_...` | Agent identity, sandbox folders, `latest_revision`, and attachment quota |
| `GET / POST /api/v1/agent/notes` | `Bearer ln_ag_...` | Search/delta-poll notes (`query`, `since_revision`) or create Markdown/text notes |
| `GET /api/v1/agent/notes/{id}` & `/by-title` | `Bearer ln_ag_...` | Read full note content, embedded attachments, and recent audit actors |
| `POST /api/v1/agent/notes/append` | `Bearer ln_ag_...` | Atomic append by `id` or `title` (`create_if_missing`, `stamp_author`, `idempotency_key`) |
| `PATCH / PUT / DELETE /api/v1/agent/notes/{id}` | `Bearer ln_ag_...` | Surgical find-and-replace (`patch`), CAS full update (`expected_revision`), or soft-delete to Trash |
| `GET / POST / DELETE /api/v1/agent/files` | `Bearer ln_ag_...` | List, upload (JSON/multipart/raw + optional auto-attach), read, download `/content`, or soft-delete files |

---

## 🚀 Quick Start (Local Development)

### Prerequisites

- **Go**: 1.22 or higher
- **Node.js**: (optional, only for `node --check` validation of frontend scripts)

### Running Locally (Dev Mode)

In development mode, Google OAuth can be bypassed using `AUTH_MODE=dev`.

```bash
AUTH_MODE=dev \
APP_ENV=development \
SESSION_SECRET=local-dev-secret-key-32-bytes-long \
TURSO_DATABASE_URL=file:/tmp/litenotes.db \
ATTACH_LOCAL_DIR=/tmp/litenotes-attachments \
PORT=8091 \
go run ./cmd/server
```

Open your browser at **`http://127.0.0.1:8091`** and click "Masuk lokal" to log in with a test user.

---

## ⚙️ Environment Variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `PORT` | No | `8091` | Server HTTP port |
| `LISTEN_HOST` | No | `127.0.0.1` | Host interface to bind |
| `APP_ENV` | No | `development` | `development` or `production` |
| `AUTH_MODE` | No | `google` | `google` (production) or `dev` (local mock) |
| `SESSION_SECRET` | **Yes** | — | 32-byte secret key for signing session cookies |
| `SESSION_TTL` | No | `720h` | Session cookie lifetime; renewed at most once a day while the app is used |
| `SESSION_MAX_AGE` | No | `2160h` | Longest a session can keep renewing after a Google sign-in (90 days), then sign-in is required again |
| `TURSO_DATABASE_URL` | **Yes** (Prod) | — | Turso database URL (`libsql://...`) or `file:...` |
| `TURSO_AUTH_TOKEN` | **Yes** (Prod) | — | Auth token generated from Turso CLI |
| `GOOGLE_CLIENT_ID` | **Yes** (Prod) | — | Google OAuth 2.0 Client ID for GIS authentication |
| `ALLOW_LOCAL_SQLITE` | No | `0` | Set `1` to allow `file:` databases in production mode |
| `ATTACH_LOCAL_DIR` | No | — | Local attachment storage for `AUTH_MODE=dev` only |
| `ATTACH_MAX_BYTES` | No | `10485760` | Maximum bytes per attachment |
| `ATTACH_USER_QUOTA_BYTES` | No | `536870912` | Per-user attachment quota |
| `ATTACH_GLOBAL_CAP_BYTES` | No | `8589934592` | Global attachment storage cap |

---

## 📦 Building for Production

### Verify Code & Assets

```bash
# Run Go unit tests
go test ./...

# Validate frontend JavaScript syntax
node --check web/dist/app.js
node --check web/dist/sw.js

# Browser tests for app launch (builds and runs the server itself; needs Go + Node)
cd web/e2e && npm ci && npx playwright install chromium && npm test
```

### Cross-Compile Binary

Because PWA assets in `web/dist` are embedded into the binary via `go:embed`, compiling produces a single deployable executable.

```bash
# Example: Cross-compile for the current Linux AMD64 production VM
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags='-s -w' \
  -o build/litenotes-linux-amd64 ./cmd/server
```

For detailed deployment instructions, systemd service setup, and database migration steps, refer to [`deploy/README.md`](deploy/README.md).

---

## 📂 Project Structure

```
.
├── cmd/server/         # Go server (entrypoint, routes, auth, sync, attachments)
│   ├── main.go         # Server entry point & API endpoints
│   ├── apikeys.go      # Scoped API key management, Bearer auth cache, and rate limits
│   ├── agent.go        # AI Agent Playground core service & /api/v1/agent/* REST handlers
│   ├── mcp.go          # Remote MCP Streamable HTTP (/mcp) JSON-RPC 2.0 handler
│   ├── attachments.go  # Upload, preview/download, quota, and storage handlers
│   ├── encryption.go   # Optional AES-256-GCM server-side encryption at rest
│   ├── share.go        # Share links: owner endpoints and the public read endpoint
│   ├── middleware.go   # Access logging, rate limiting, CORS, security headers
│   ├── schema.sql      # Database schema (SQLite / Turso)
│   └── *_test.go       # Server integration, security, MCP, and unit tests
├── web/                # Frontend PWA source & embedded assets
│   ├── embed.go        # //go:embed dist/* directive
│   ├── dist/           # HTML, CSS, JS, PWA Service Worker & icons (share.* = public share page, md.* = Markdown renderer)
│   └── e2e/            # Browser tests for app launch (Playwright, not embedded)
├── deploy/             # Deployment guides and systemd unit files
│   └── README.md       # Deployment & operations runbook
├── PRD-notepad-pwa.md  # Detailed Product Requirement Definition
└── README.md           # Project documentation
```

---

## 📜 License

MIT License. Free to use, modify, and self-host.
