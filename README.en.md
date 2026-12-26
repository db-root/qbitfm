# qbitfm · qBittorrent file-consistency auditor

<p align="center"><img src="docs/brand/logo-lockup.png" alt="qbitFM" width="520"></p>


> Find torrents whose files are already gone from disk but which still sit in qBittorrent as "100% seeding" zombies — and clean them up before they quietly re-download tens of gigabytes.

> **Not affiliated with the qBittorrent project.** qBittorrent is a trademark of its respective owners; this tool merely talks to its WebUI API.
> 中文文档见 [README.md](README.md)。

qBittorrent does not scan the disk on its own, and apps such as media servers or photo libraries delete files without telling it. The result is a familiar failure mode: the file is long gone, the torrent still reports **100% seeding** — until one day a recheck or a resumed download pulls several gigabytes (or several hundred) back onto your disk.

**qbitfm** reads each torrent's file list through the qBittorrent WebUI API, `stat`s every real file, classifies the result as **OK / partially missing / fully missing (zombie)**, and lets you delete zombie torrents from a single web page.

![Overview](docs/screenshots/desktop/01-overview.png)

---

## Why

I seed from qBittorrent on a NAS, and media/photo apps delete files **without telling qBittorrent**. The same failure repeats:

- the file is long gone, yet the torrent still claims **100% seeding**;
- one day a recheck or a stray "Resume" pulls gigabytes (sometimes hundreds) back;
- manual checking does not scale past a few dozen torrents — open each one, copy the save path, `ls` the directory;
- rechecking everything to find out costs disk I/O and bandwidth, and on private trackers counts as download traffic.

So the goal is deliberately narrow: **answer one question as fast and safely as possible — which torrents no longer have their files on disk?**

- **Fast**: only `stat` metadata, never file contents — hundreds of torrents in seconds.
- **Accurate**: still-downloading torrents are classified separately, never reported as missing.
- **Safe**: read-only by default; deleting a torrent keeps files unless you tick the box; fill/force-check spell out the cost and ask for confirmation.
- **Simple**: single static binary with an embedded UI, zero external dependencies, runs with read-only mounts, collects no data at all.

> It does not replace qBittorrent; it only adds the one thing qBittorrent refuses to do: **reconcile the disk with the torrent list**.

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
- **Export .torrent files**: select one or more torrents and use Export → Export .torrent to download them (multiple are zipped), so you can keep an archive after deleting the files
- **Pause / resume**: triage torrents you intend to repair later
- **Recheck & refill (v0.5.0)**: resets every file of that torrent back to priority 1 (clearing any leftover "do not download" flags), rechecks it, and then **actually starts downloading** the missing pieces. Available on `partial` rows and, with heavier wording, on `zombie` rows. The dialog states total size / missing size / bandwidth and disk I/O / private-tracker download accounting. Capped at 3 torrents per request (enforced server-side)
- **Force recheck (verify only, v0.5.0)**: available on every row — including `ok` ones — to catch *corrupted or replaced* files that a `stat`-only audit cannot see. Reads the whole torrent; **never starts downloading**
- **Disabled-file awareness**: rows show `N files disabled` when some files have priority 0 (set by you or another tool); refilling restores them automatically
- **Read-only mount is enough**: file deletion is performed by qBittorrent itself; this tool needs no write access
- **Browser-side settings (v0.4.x)**: view, test and change the qBittorrent connection (URL / username / password) plus listen address, path map and TTLs from the UI — saved straight into the config file and applied immediately (`listen` needs a restart). Passwords are written 0600 and never echoed back by any API or log
- **Config backup**: Settings offers "Export config / Import config" — export the current settings as JSON and import it to restore them on another machine or after a reinstall. The export never contains the qBittorrent password or the access token, and importing never changes the existing password (files carrying password or token fields are rejected)
- **Resizable & sortable table (v0.6.0)**: drag any column edge (double-click to reset, widths persisted); click 状态/name/category/size/missing headers to cycle asc → desc → default
- **Single binary with embedded UI**: no Node/Python runtime, image under ~10 MB

| Screenshots |
|---|
| ![Overview (summary cards, filters and torrent list)](docs/screenshots/desktop/01-overview.png) |
| ![Missing-file detail (paths, sizes, size-mismatch detail and inline actions)](docs/screenshots/desktop/02-missing-detail.png) |
| ![Group by directory (torrent count, total size, per-state counts, missing size)](docs/screenshots/desktop/03-by-directory.png) |
| ![Settings (qBittorrent connection, path mapping and config backup)](docs/screenshots/desktop/04-settings.png) |
| ![Path-mismatch banner (missing save paths and locally visible directories)](docs/screenshots/desktop/05-path-guide.png) |

> Desktop (1920×1080) shown above. Each scene also has tablet (1600×1200) and mobile (750×1624) versions under [docs/screenshots](docs/screenshots) (`tablet/`, `mobile/`).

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
    volumes:
      - /data/qbit:/data/qbit:ro   # must match qBittorrent's save path exactly
      - ./config:/config           # config file + token file (auto-created on first run)
```

There is **no `environment` section**: qbitfm never reads environment variables, everything lives in the config file.

```bash
docker compose up -d
# first run creates ./config/qbitfm.json (0600) and ./config/token (0600)
# put qbitUrl / qbitUser / qbitPass into ./config/qbitfm.json, then:
docker compose restart qbitfm
# read the token, then open the one-time bootstrap URL
docker exec qbitfm /qbitfm -print-token
# http://<host>:18099/?token=<TOKEN>
# afterwards just open http://<host>:18099/ — the address bar never contains the token
```

> **The mounted path must match the save path qBittorrent reports.** If qBittorrent says `/data/qbit/...`, the container must see the very same absolute path, otherwise every torrent is misclassified as a zombie.

If the in-container path differs from what qBittorrent reports (e.g. you mount at `/downloads`), translate it with `pathMap` in the config file:

```json
{ "pathMap": {"/data/qbit": "/downloads"} }
```

In the UI and in the array/string form, write one `local:container` pair per line (same as docker-compose volume syntax); the old `local=container` form is still accepted.

### Option 2: Run the binary

```bash
make build        # requires Go 1.22+
./qbitfm -config ~/.config/qbitfm/config.json
# first run creates that config file (0600) plus token (0600); edit qbitUrl / listen and restart
```

There are only four flags: `-config`, `-version`, `-print-token`, `-rotate-token`. Everything else lives in the config file.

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
cat > /tmp/qbitfm-dev.json <<'JSON'
{
  "listen": "127.0.0.1:28080",
  "qbitUrl": "http://127.0.0.1:18999",
  "pathMap": {"/vol2/1000/qbit": "/tmp/qbit-mock/vol2/1000/qbit"}
}
JSON
go run . -config /tmp/qbitfm-dev.json
```

---

## Configuration

**The config file is the only source of configuration.** No environment variables are read at all; the only flags are these four:

| Flag | Description |
|---|---|
| `-config` | Config file path. Defaults adapt to the environment: `/config/qbitfm.json` in containers, `~/.config/qbitfm/config.json` for a plain binary, `/etc/qbitfm/config.json` as a fallback |
| `-print-token` | Print the current access token (reads the token file), then exit |
| `-rotate-token` | Generate a new token into the token file, then exit (restart the service to apply) |
| `-version` | Print version, commit, Go version and platform, then exit |

### Config file

```json
{
  "listen": "0.0.0.0:18099",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "",
  "qbitPass": "",
  "pathMap": {"/vol2/1000/qbit": "/data/qbit"},
  "sessionTTL": "168h",
  "rotateGrace": "10m",
  "timeoutSeconds": 30,
  "logRotateDays": 7
}
```

| Field | Default | Description |
|---|---|---|
| `listen` | `0.0.0.0:18099` in containers, `127.0.0.1:18080` otherwise | Listen address (auto-detected; the config file wins). **Requires a restart to take effect** |
| `qbitUrl` | `http://127.0.0.1:10001` | qBittorrent WebUI base URL |
| `qbitUser` | empty | qBittorrent WebUI username; empty = rely on IP whitelist |
| `qbitPass` | empty | qBittorrent WebUI password, used together with `qbitUser` |
| `pathMap` | `{}` | Path mapping object `{"local": "container"}`; the array/string form uses `["/a:/b"]` (the old `=` separator is still accepted) |
| `sessionTTL` | `168h` | Browser session cookie lifetime |
| `rotateGrace` | `10m` | How long the previous token keeps working after a rotation |
| `timeoutSeconds` | `30` | Per-request timeout when talking to qBittorrent |
| `logRotateDays` | `7` | Plain action-log retention in days (1–30); older days are zipped per month into `logs/archive/actions-YYYY-MM.zip`, total retention 30 days |

Everything is optional; on first start a config file with defaults is **created for you** (mode 0600). A broken config file never blocks startup: the service comes up with defaults and reports the reason in the log and in the UI (`configError`).

### Token file

The token only ever comes from `<config dir>/token` (0600): `/config/qbitfm.json` → `/config/token`. If the file is missing it is generated on startup; if the directory is read-only the token only lives in memory for that run (the log warns).

> **Backup = back up the `config/` directory.** It holds the qBittorrent URL, credentials, path map and token.

### Migrating from 0.8.0 and earlier

Older deployments configured everything through `TOKEN` / `QBIT_URL` / `QBIT_USER` / `QBIT_PASS` / `LISTEN_ADDR` / `PATH_MAP` / `CONFIG_FILE`; the new build reads none of them.

1. **Write the old values into the config file** (the old `CONFIG_FILE` path, `/config/qbitfm.json` by default): `LISTEN_ADDR`→`listen`, `QBIT_URL`→`qbitUrl`, `QBIT_USER`→`qbitUser`, `QBIT_PASS`→`qbitPass`, `PATH_MAP` (comma-separated `from=to`)→`pathMap` object (in the config file prefer `local:container`; the old `=` form is still accepted). `chmod 600` the file.
2. **Write the old token into the token file** so bookmarks and scripts keep working: `printf '%s\n' '<old TOKEN>' > config/token && chmod 600 config/token`. If you never set `TOKEN`, do nothing — a token is generated and printed at startup.
3. **Delete the environment variables**: drop the whole `environment:` section from compose, and remove `TOKEN`/`QBIT_*`/`LISTEN_ADDR`/`PATH_MAP`/`CONFIG_FILE` from `docker run -e`, systemd `Environment=` and `.env` files. Then restart.

The startup log prints `config=<path> listen=<addr> token=<file|temp|none>` — seeing that means the values really come from the file.

Authentication has two entry points and the browser address bar **never carries the token**:

- **Browser**: the login form POSTs the token once; the server replies with a signed `HttpOnly` + `SameSite=Strict` session cookie (7 days by default, configurable with `-session-ttl` / `SESSION_TTL`). `?token=…` on `/` is a **one-time bootstrap**: it redirects (302) to a clean `/`; `#token=…` is stripped by the frontend with `history.replaceState` before the login call.
- **CLI / scripts**: the `X-Token: …` header or `Authorization: Bearer …`.

`?token=` and the legacy plain `Cookie: token=…` no longer authenticate API calls. Session-cookie write requests must also send `X-Requested-With: qbitfm` (CSRF), and failed logins are rate-limited per IP (10 per 15 min). See [docs/AUTH.md](docs/AUTH.md) (Chinese) for the threat model.

If `qbitUser` is set but `qbitPass` is empty, a warning is logged at startup.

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
| POST | `/api/torrents/export` | **Export .torrent files**: JSON body `{"hashes":[…]}` (1..200); one hash returns a `.torrent`, several are zipped; read-only, not logged |
| GET | `/api/logs` | Parsed action-log entries for the last `days` days (default 7, 1–30); auth required |
| GET | `/api/logs/download?days=1\|15\|30` | Download action logs for the chosen window (plaintext + monthly archives as one zip, `qbitfm-logs-YYYYMMDD.zip`); auth required |

```bash
# CLI/scripts use the X-Token header (?token= in the URL is only for the one-time browser bootstrap)
curl -s -H "X-Token: $TOKEN" "http://127.0.0.1:18099/api/audit?refresh=1" \
  | jq '{total,ok,partial,zombie,zombieBytes}'

# read the current token (file-based source)
qbitfm -print-token                          # binary / systemd
docker exec qbitfm /qbitfm -print-token      # Docker (replace the container name)
```

> Not signed in? The sign-in dialog shows the token file path (binary/Docker builds also show the command to print it; in the fnOS App Store build the token is required in the install wizard, 4–32 characters).
> The container image is built `FROM scratch` — there is **no shell**, so use `docker exec <container> /qbitfm …`, never `docker exec -it … sh`.

Full response schema: [`docs/API.md`](docs/API.md) (Chinese).

---

## Security

- Listen on your LAN only, or put it behind a reverse proxy with HTTPS and authentication
- **Auth is on by default**: a token is generated on first start and persisted to `<config dir>/token` (0600); the startup log only shows its source, not the token value (use `-print-token` to read it). There is no env-var switch. Write your own fixed value into `token` if you need one. The UI can delete torrents; even though files are kept by default, that is still a destructive operation
- **Token rotation**: Settings offers "Rotate access token" — re-authenticate with the current token, optionally auto-generate the new one. The new token is shown **once**, the old one stays valid for 10 minutes (`rotateGrace`), and the current browser is re-issued a session cookie (you are not logged out). There is **no** "disable auth" switch
- Mount data volumes **read-only**; this tool never deletes files itself — with `deleteFiles=true` qBittorrent performs the deletion under its own process permissions
- If you must expose it publicly, terminate TLS in front of it, forward `X-Forwarded-Proto: https` (so the cookie gets `Secure`) and keep the token out of logs, browser history and chat messages
- Rotate the token in the UI (old token dies after 10 minutes) or run `qbitfm -rotate-token` and restart if the token leaked
- The qBittorrent credentials you configure are only used to call `/api/v2/auth/login` on your own instance; nothing is sent anywhere else

Found a vulnerability? Please follow [SECURITY.md](SECURITY.md) — do **not** open a public issue.

---

## FAQ

**Q: In the fnOS App Store build, I get "读取 qbit 失败 ... HTTP 403".**

qBittorrent is rejecting qbitFM (403 = reachable but not authorized). Either fill in the qBittorrent URL and username/password under Settings → qBittorrent connection, or add qbitFM's host/source IP to qBittorrent's WebUI whitelist.

**Q: In the fnOS App Store build, every torrent is missing / the download folder is unreadable.**

The store build runs as the dedicated qbitfm package user and cannot read user directories by default. Add the qBittorrent download directory under fnOS App Center → qbitFM → App settings → Authorized directories. **Read-only access is sufficient**: qbitFM only stats/reads files; recheck, refill and torrent deletion go through the qBittorrent WebUI API and never write files directly. For the same reason the listen port is set by the install wizard and cannot be changed in the app (the fnOS desktop entry port is fixed at install time).

**Q: Every torrent shows as "fully missing (zombie)" / missing — is my disk broken?**

Nine times out of ten it is **not** the disk: the container mount path does not match the `save_path` reported by qBittorrent. qBittorrent says files live at `/vol2/1000/qbit/...`, but qbitfm cannot see them at the same absolute path inside the container, so everything is flagged as missing.

- The easiest fix is to **mount the parent directory** instead of a single download folder (covers every download directory qBittorrent uses):

  ```yaml
  volumes:
    - /vol2:/vol2:ro      # recommended: every absolute path reported by qBittorrent lines up
    - ./config:/config
  ```

- If the container really must use a different path (e.g. mounting only to `/data/qbit`), translate it with `pathMap`:

  ```json
  { "pathMap": {"/vol2/1000/qbit": "/data/qbit"} }
  ```

  Only the prefix is translated: `/vol2/1000/qbit/Movies/x.mkv` → `/data/qbit/Movies/x.mkv`. You can also edit it in Settings → Path map (one `local:container` per line); the "Check mapping" button next to it verifies the local paths on the spot (check only, saves nothing).

- Verify: expand any row to see the "saved at" path, or run `docker exec qbitfm ls "<save_path>"`. If the path lines up and files are still missing, follow the troubleshooting list below.
- See [Quick start · Docker Compose](#option-1-docker-compose-recommended), [Configuration · Config file](#config-file) and [docs/DEPLOY.md](docs/DEPLOY.md).

**Q: Every torrent shows as "fully missing (zombie)" (detailed checks).**
The paths do not line up. Check that `ls <save_path>` inside the container has content and matches qBittorrent's save path exactly; if not, use `pathMap` in the config file.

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

- [x] Recheck / refill button (v0.2.0)
- [x] Username/password login for qBittorrent WebUI (`qbitUser`/`qbitPass` in the config file)
- [x] **Folder aggregation view** (group by `savePath`; sortable by size/count/status; the list already sorts by size/missing)
- [ ] CSV / JSON report export
- [ ] Packaging for the fnOS app store (checklist in `docs/DEPLOY.md`)

## License

MIT, see [LICENSE](LICENSE).
