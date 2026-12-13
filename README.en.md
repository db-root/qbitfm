# qbitfm · qBittorrent file-consistency auditor

<p align="center"><img src="docs/brand/logo-lockup.png" alt="qbitFM" width="520"></p>


> Find torrents whose files are already gone from disk but which still sit in qBittorrent as "100% seeding" zombies — and clean them up before they quietly re-download tens of gigabytes.

> **Not affiliated with the qBittorrent project.** qBittorrent is a trademark of its respective owners; this tool merely talks to its WebUI API.
> 中文文档见 [README.md](README.md)。

qBittorrent does not scan the disk on its own, and apps such as media servers or photo libraries delete files without telling it. The result is a familiar failure mode: the file is long gone, the torrent still reports **100% seeding** — until one day a recheck or a resumed download pulls several gigabytes (or several hundred) back onto your disk.

**qbitfm** reads each torrent's file list through the qBittorrent WebUI API, `stat`s every real file, classifies the result as **OK / partially missing / fully missing (zombie)**, and lets you delete zombie torrents from a single web page.

![Overview](docs/images/overview.png)

---

## Why

- qBittorrent has no notion of "the file was deleted behind my back"; the entry stays and looks healthy.
- Manual checking means opening the torrent, reading the save path, and `ls`-ing directories one by one — unworkable past a few dozen torrents.
- Blindly rechecking/resuming to "see" what is missing costs disk I/O and bandwidth, and on private trackers counts as download traffic.

qbitfm answers one question quickly and safely: **which torrents no longer have their files on disk?**

## Features

- **Consistency audit**: torrent list × real files, compared file by file; seconds for hundreds of torrents (only `stat`, never reads content)
- **Five-way classification** (evaluated in this order)
  - `unknown` — file list could not be fetched, or is empty (metadata not ready)
  - `ok` — all files present
  - `incomplete` — progress < 0.999 and the torrent is not paused; missing files are expected here and are **not** reported as damage
  - `zombie` — every file missing; only an empty shell is left
  - `partial` — anything in between
- **Missing-file detail**: expand a row to see full paths and sizes, copy all paths in one click (accordion: one row open at a time)
- **Search**: filter by name / save path / content path / category / missing-file path; space-separated keywords are ANDed, matches highlighted
- **Delete torrents**: confirmation dialog, **files are kept by default**; tick "also delete files on disk" to remove them too (the option turns red as a warning)
- **Pause / resume**: triage torrents you intend to repair later
- **Recheck & refill (v0.5.0)**: resets every file of that torrent back to priority 1 (clearing any leftover "do not download" flags), rechecks it, and then **actually starts downloading** the missing pieces. Available on `partial` rows and, with heavier wording, on `zombie` rows. The dialog states total size / missing size / bandwidth and disk I/O / private-tracker download accounting. Capped at 3 torrents per request (enforced server-side)
- **Force recheck (verify only, v0.5.0)**: available on every row — including `ok` ones — to catch *corrupted or replaced* files that a `stat`-only audit cannot see. Reads the whole torrent; **never starts downloading**
- **Disabled-file awareness**: rows show `N files disabled` when some files have priority 0 (set by you or another tool); refilling restores them automatically
- **Read-only mount is enough**: file deletion is performed by qBittorrent itself; this tool needs no write access
- **Browser-side settings (v0.4.x)**: view, test and change the qBittorrent connection (URL / username / password) from the UI — no restart needed. Precedence: config file > environment variables. The access `TOKEN` stays env-only on purpose (so the UI can never lock you out). Passwords are written 0600 and never echoed back by any API or log
- **Resizable & sortable table (v0.6.0)**: drag any column edge (double-click to reset, widths persisted); click 状态/name/category/size/missing headers to cycle asc → desc → default
- **Single binary with embedded UI**: no Node/Python runtime, image under ~10 MB

| Screenshots |
|---|
| ![Missing-file detail](docs/images/detail.png) |
| ![Delete confirmation](docs/images/delete-modal.png) |
| ![Recheck entry inside the detail area](docs/images/recheck-detail.png) |
| ![Recheck dialog with stated costs](docs/images/recheck-confirm.png) |

---

## How it works

```
       qBittorrent WebUI API                 local filesystem
                │                                │
   ① /api/v2/torrents/info                      │
      → hash / name / save_path / size / state  │
                │                                │
   ② /api/v2/torrents/files?hash=…              │
      → per-file relative path + size            │
                │                                │
                └────────────┬───────────────────┘
                             ▼
        ③ absolute path = map(save_path) + "/" + relative path
                             ▼
                      os.Stat(absolute path)
                   ┌─────────┴─────────┐
              missing │                   │ present
                   ▼                   ▼
        record path + size            count as OK
                             ▼
              classified as unknown / ok / incomplete / zombie / partial
```

The subtle part is **path joining**: qBittorrent's `save_path` is the category directory (e.g. `/data/qbit/movies`), while each entry in the file list already contains the torrent's own folder (e.g. `Some.Movie.2023/b.mp4`). Only the concatenation of the two is the real path.

Design details (concurrency, caching, classification rules, failure modes, security model) are in [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) (Chinese).

---

## Quick start

### Option 1: Docker Compose (recommended)

```yaml
services:
  qbitfm:
    image: ghcr.io/<owner>/qbitfm:latest
    container_name: qbitfm
    restart: unless-stopped
    network_mode: host          # reach the host's qBittorrent WebUI directly
    environment:
      - LISTEN_ADDR=0.0.0.0:18099
      - QBIT_URL=http://127.0.0.1:10001
      # No TOKEN needed: it is generated into /config/token on first run and can be rotated in the UI
      - CONFIG_FILE=/config/qbitfm.json
    volumes:
      - /data/qbit:/data/qbit:ro   # must match qBittorrent's save path exactly
```

```bash
docker compose up -d
# first run: the token is printed in the container log
docker logs qbitfm | grep -i token
# open the one-time bootstrap URL: it 302-redirects to a clean / and sets a session cookie
# http://<host>:18099/?token=<TOKEN>
# afterwards just open http://<host>:18099/ — the address bar never contains the token
```

> **The mounted path must match the save path qBittorrent reports.** If qBittorrent says `/data/qbit/...`, the container must see the very same absolute path, otherwise every torrent is misclassified as a zombie.

If the in-container path differs from what qBittorrent reports (e.g. you mount at `/downloads`), translate it with `PATH_MAP`:

```yaml
      - PATH_MAP=/data/qbit=/downloads
```

### Option 2: Run the binary

```bash
make build        # requires Go 1.22+
./qbitfm \
  -addr 0.0.0.0:18099 \
  -qbit http://127.0.0.1:10001 \
  -token "$(openssl rand -hex 16)"
```

Or grab a prebuilt archive from the Releases page (`qbitfm_<version>_<os>_<arch>.tar.gz`, Windows `.zip`) and verify it against `checksums.txt`.

```bash
./qbitfm -version
qbitfm 0.3.0
  commit:   1a2b3c4
  go:       go1.24.x
  platform: linux/amd64
```

### Option 3: Local development (UI without a NAS)

The repository ships a fake qBittorrent API:

```bash
python3 mock/qbit_mock.py &          # fake qBittorrent on 18999 (GET /__calls shows write calls)
go run . -addr 127.0.0.1:28080 -qbit http://127.0.0.1:18999 \
         -token dev -pathmap /vol2/1000/qbit=/tmp/qbit-mock/vol2/1000/qbit
```

---

## Configuration

Command-line flags or environment variables (flags win):

| Flag | Environment | Default | Description |
|---|---|---|---|
| `-addr` | `LISTEN_ADDR` | `127.0.0.1:18080` | Listen address; in containers usually `0.0.0.0:18099` |
| `-qbit` | `QBIT_URL` | `http://127.0.0.1:10001` | qBittorrent WebUI base URL |
| `-token` | `TOKEN` | empty (auto-generated) | Access token; when empty a 32-char random token is generated, saved next to the config file and printed in the startup log |
| `-pathmap` | `PATH_MAP` | empty | Path mapping, comma-separated `from=to`, several allowed |
| `-qbit-user` | `QBIT_USER` | empty | qBittorrent WebUI username; empty = rely on IP whitelist |
| `-qbit-pass` | `QBIT_PASS` | empty | qBittorrent WebUI password, used with `QBIT_USER` (auto re-login on 401/403) |
| `-session-ttl` | `SESSION_TTL` | `168h` | Browser session cookie lifetime |
| `-rotate-grace` | `TOKEN_ROTATE_GRACE` | `10m` | How long the previous token keeps working after a rotation |
| `-print-token` | – | – | Print the current token source, value and usage (also for env-provided tokens), then exit |
| `-rotate-token` | – | – | Generate a new token into the token file, then exit (file source only; restart the service to apply) |
| `-version` | – | – | Print version, commit, Go version and platform, then exit |

Authentication has two entry points and the browser address bar **never carries the token**:

- **Browser**: the login form POSTs the token once; the server replies with a signed `HttpOnly` + `SameSite=Strict` session cookie (7 days by default, configurable with `-session-ttl` / `SESSION_TTL`). `?token=…` on `/` is a **one-time bootstrap**: it redirects (302) to a clean `/`; `#token=…` is stripped by the frontend with `history.replaceState` before the login call.
- **CLI / scripts**: the `X-Token: …` header or `Authorization: Bearer …`.

`?token=` and the legacy plain `Cookie: token=…` no longer authenticate API calls. Session-cookie write requests must also send `X-Requested-With: qbitfm` (CSRF), and failed logins are rate-limited per IP (10 per 15 min). See [docs/AUTH.md](docs/AUTH.md) (Chinese) for the threat model.

If `QBIT_USER` is set but `QBIT_PASS` is empty, a warning is logged at startup.

---

## HTTP API

| Method | Path | Description |
|---|---|---|
| GET | `/` | Single-page UI |
| GET | `/healthz` | Health check, returns `ok` |
| GET | `/api/audit` | Audit report (60 s cache); `?refresh=1` forces a rescan |
| POST | `/api/login` | Exchange a token for a session cookie (JSON `{token}` or form `token=…`); 403 on bad token, 429 when rate-limited |
| POST | `/api/logout` | Clear the session cookie |
| GET | `/api/session` | Session state and token source (`authed/tokenSource/canRotate/tokenPath`); never returns the token |
| POST | `/api/token/rotate` | Rotate the access token (re-auth required; file-based tokens only) |
| POST | `/api/torrents/delete` | Delete torrents; form fields `hashes=a\|b`, `deleteFiles=true\|false` |
| POST | `/api/torrents/pause` | Pause torrents; form field `hashes=…` |
| POST | `/api/torrents/resume` | Resume torrents; form field `hashes=…` |
| POST | `/api/torrents/recheck` | Recheck (refill); form field `hashes=…`, max 3 per request, never auto-resumes |

```bash
# CLI/scripts use the X-Token header (?token= in the URL is only for the one-time browser bootstrap)
curl -s -H "X-Token: $TOKEN" "http://127.0.0.1:18099/api/audit?refresh=1" \
  | jq '{total,ok,partial,zombie,zombieBytes}'

# read the current token (file-based source)
qbitfm -print-token                          # binary / systemd
docker exec qbitfm /qbitfm -print-token      # Docker (replace the container name)
/var/apps/qbitfm/cmd/token                   # fnOS FPK
```

> Not signed in? The sign-in dialog tells you exactly which command to run on the server.
> The container image is built `FROM scratch` — there is **no shell**, so use `docker exec <container> /qbitfm …`, never `docker exec -it … sh`.

Full response schema: [`docs/API.md`](docs/API.md) (Chinese).

---

## Security

- Listen on your LAN only, or put it behind a reverse proxy with HTTPS and authentication
- **Auth is on by default**: leaving `TOKEN` empty no longer disables auth — a random token is generated, persisted to `<config dir>/token` (0600) and printed to the startup log. Set `TOKEN` explicitly if you need a fixed value. The UI can delete torrents; even though files are kept by default, that is still a destructive operation
- **Token rotation**: when the token comes from the token file, Settings offers "Rotate access token" — re-authenticate with the current token, optionally auto-generate the new one. The new token is shown **once**, the old one stays valid for 10 minutes, and the current browser is re-issued a session cookie (you are not logged out). With `TOKEN` env var the panel is read-only. There is **no** "disable auth" switch
- Mount data volumes **read-only**; this tool never deletes files itself — with `deleteFiles=true` qBittorrent performs the deletion under its own process permissions
- If you must expose it publicly, terminate TLS in front of it, forward `X-Forwarded-Proto: https` (so the cookie gets `Secure`) and keep the token out of logs, browser history and chat messages
- Rotate the token in the UI (old token dies after 10 minutes) or run `qbitfm -rotate-token` and restart if the token leaked
- The qBittorrent credentials you configure are only used to call `/api/v2/auth/login` on your own instance; nothing is sent anywhere else

Found a vulnerability? Please follow [SECURITY.md](SECURITY.md) — do **not** open a public issue.

---

## FAQ

**Q: Every torrent shows as "fully missing (zombie)".**
The paths do not line up. Check that `ls <save_path>` inside the container has content and matches qBittorrent's save path exactly; if not, use `PATH_MAP`.

**Q: Why do qBittorrent write endpoints return 400?**
Most qBittorrent write endpoints only accept `application/x-www-form-urlencoded`; a JSON body yields 400. This project encodes forms.

**Q: Can it detect "file exists but is corrupted"?**
No. It only checks existence. Content integrity requires qBittorrent's recheck, which reads everything and is slow.

**Q: Will it delete my data automatically?**
No. Every write action needs a click and a confirmation; `deleteFiles` defaults to off; recheck never auto-resumes.

**Q: Why does a `partial` torrent show as stopped/error in qBittorrent?**
Because qBittorrent notices the missing pieces too and stops seeding. That is exactly the signal this tool surfaces before you decide to recheck and refill.

**Q: Does it work with a private tracker?**
Yes, but a recheck/refill counts as download traffic. The confirmation dialog says so; keep batches small.

**Q: How large is the image?**
Roughly 10 MB (static binary + `ca-certificates`/`tzdata` in an Alpine base).

---

## Roadmap

- [x] Recheck / refill button (v0.2.0, see `docs/BACKLOG.md` B-001)
- [x] Username/password login for qBittorrent WebUI (`QBIT_USER`/`QBIT_PASS`)
- [ ] Scheduled daily audit + notifications (webhook / Telegram)
- [ ] Category aggregation view, sorting by size
- [ ] CSV / JSON report export
- [ ] Packaging for the fnOS app store (checklist in `docs/DEPLOY.md`)

## License

MIT, see [LICENSE](LICENSE).
