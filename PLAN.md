# Vidhikosh: plan

*Working name. Written 2 Dec 2026, revised the same day for bucket-only state. This file is the plan, kept in step with what is built; section 15 says where it stands.*

A **new, separate project**, not a fork of the feed reader. **Private GitHub repo** until it is built and tested, then public.

A self-hosted, open-source library of Indian tax and regulatory documents. It fetches originals straight from government sources, keeps the real PDF, reads it (with OCR where needed), makes it searchable in milliseconds, and serves it to people through a good UI and to AI through MCP.

## 1. Rules the app follows

1. **Official originals only.** Every document keeps its official URL, SHA-256, fetch time and the raw file. News sites and publishers' headnotes are never stored.
2. **Never bypass access controls.** No CAPTCHA solving, no working around a 403. Such sources go through manual upload or official access (section 5).
3. **Polite fetching.** Honest user agent, one request at a time per host, per-host delay, conditional requests, robots.txt respected.
4. **TLS always verified.** Some government servers omit an intermediate certificate. Ship those as *intermediates* that must chain to a system root, never as new roots and never `InsecureSkipVerify`.
5. **Show where text came from.** Each page is marked: text layer, server OCR, or browser OCR. Search and MCP results cite document and page.
6. **The bucket is the only thing that must survive.** Containers and local disks are disposable (section 3).
7. **No build-time Node.** Plain HTML, CSS and JS embedded in the Go binary.

## 2. Stack

| Part | Choice | Why |
|---|---|---|
| Language | Go, one binary: `app`, or `agent` for a remote fetcher | One container to run |
| Database | SQLite (`modernc.org/sqlite`, pure Go), replicated to the bucket with Litestream | No database server, no volume to protect |
| Search | SQLite FTS5 in its own rebuildable file | 0.2–31 ms measured, see section 7 |
| Vectors (later) | `sqlite-vec` through modernc | Same file approach |
| Files | Any S3 API: R2, AWS S3, MinIO, B2; local disk if no bucket is configured | Set by environment variables |
| Jobs | Small queue table in SQLite | Retries, schedules and priorities without Redis |
| PDF text | `pdftotext` (Poppler) | Page-level text and layout |
| Server OCR | Tesseract, `eng` + `hin` | Tested on a real DGFT scan: English near perfect |
| Browser OCR | tesseract.js first; PaddleOCR (ONNX) as a later swap | WASM, self-hosted, no CDN |
| PDF viewer | PDF.js, vendored | Page jump, text selection, highlights |
| UI | Go templates + a little plain JavaScript, hand-written CSS | Fast, no npm |
| Login | Mailcow OAuth2, Microsoft, Google, any OIDC issuer; set up in admin | Invite-only by default |
| MCP | Official Go SDK (`modelcontextprotocol/go-sdk`) | Streamable HTTP |

**Why not the alternatives**

| Option | Verdict |
|---|---|
| Postgres | Works well, but it is a second stateful service with a volume. Not needed at this size. A managed Postgres is the escape route if we outgrow SQLite (section 16). |
| SlateDB | Object-storage key-value store. No full-text search, and the Go binding found dates from Oct 2024. |
| LanceDB | Full-text and vectors on S3, but reported S3 query latency is 100–500 ms, and I found no Go SDK. |
| Iceberg / Delta | Overkill. Built for analytics scans by many engines, not for finding one document in milliseconds or updating one row. |
| **Parquet** | Useful as an **export**: nightly Parquet of the catalogue in the bucket, for analysis and as an independent rebuild path. Not the live database. |
| Searching S3 directly | Every query pays several network round trips. Local index with S3 as the durable copy is faster. |

## 3. Architecture: stateless app, stateful bucket

```
 government sites ---> [ one container, disposable ] <---> S3 / R2 bucket
                         fetch, OCR, parse                  originals
                         web UI, admin, MCP                 page text
                         local SQLite = cache               app.db  (periodic)  
                                                            search index snapshots
```

| What | Durable copy in the bucket | Local copy | If the container dies |
|---|---|---|---|
| PDFs, page text, thumbnails | Yes, written first | Small cache | Nothing lost |
| `app.db`: users, settings, OAuth grants, notes, catalogue, jobs | Litestream, every sync interval (default 1 minute) | Yes | Up to one interval of writes on a hard crash, none on a clean stop |
| `search.db`: full-text index | Snapshot, daily by default | Yes | Re-downloaded, then caught up from the catalogue |
| Vectors (later) | With the snapshot | Yes | Same |

**Sync schedule, set in admin**

| Setting | Default | Range |
|---|---|---|
| `app.db` sync interval | 1 minute | 1 second to 1 day |
| Search snapshot | Daily | Hourly to weekly, or manual |
| Parquet export, mirror bucket | Nightly | Off to hourly |

- A sync runs only if something changed, so a longer interval also means fewer bucket requests.
- **Always synced at once, whatever the interval:** clean shutdown, handing over the writer lease, before a migration, and the **Sync now** button.
- Optional, on by default: **sync within 5 seconds after a change people cannot redo** (notes, settings, users, sign-in providers). Fetched documents can wait, because the originals are already in the bucket and discovery finds them again.
- A crash can also undo token rotation, so someone may have to sign in or reconnect an MCP app. Nothing worse.
- Admin shows the last sync, unsynced changes, and the most that a crash would lose right now. It warns above 15 minutes.
- The writer lease has its own short heartbeat and does **not** follow this setting.
- The stop timeout in Coolify must allow the final sync; the compose file sets it.

**Start-up**
1. Read the bucket's marker file. If it exists but `app.db` cannot be restored, **stop**. Never start empty over real data.
2. Restore `app.db`, download the newest `search.db` snapshot, apply changes since.
3. Serve reads at once; take the writer lease before any write.
4. No bucket configured: use local disk and say so clearly in admin.

**One writer, safe deploys.** Two containers can overlap, and two writers on one replica path would corrupt it. (Coolify overlaps them only for a Dockerfile resource. For a compose resource it stops the old one first, so a deploy is a short outage.)
- A lease object in the bucket, taken with conditional writes, allows one writer. Litestream's Go code includes an S3 leaser; its CLI did not use it as of June 2026, so we embed the library or manage the lease ourselves.
- The new container becomes healthy as a **read-only follower**. The old one gets SIGTERM, flushes, releases the lease; the new one catches up and takes over. Writes pause for a few seconds.
- A writer that loses its lease stops writing immediately.
- Conditional writes: R2 documents them. MinIO depends on version. **B2 reportedly lacks them**, so there the app runs in stop-then-start mode.

**Disk is a cache.** Any free space works. The compose file mounts a volume at `/cache`; it only makes restarts faster.
- **The live database is in memory** (`DB_DIR`, a tmpfs). Litestream holds SQLite's write lock while it waits for the disk, and on a busy server that locked everyone out for seconds at a time. Pages are pinned, so they are not swapped out.
- A clean stop saves the database to the volume. The next start uses that copy only if the bucket's marker still names it and the machine has not restarted since; otherwise it restores from the bucket.
- The search index stays on the volume, and is read again only after a clean stop on the same boot; otherwise the snapshot is downloaded.
- **Writing opens before the first full copy.** The marker moves to the new generation only when that copy is in the bucket. A crash before then goes back to the generation before, which is what a crash in that minute would have cost anyway.

**The bucket becomes the single point of failure**, so: object versioning where the provider has it, an optional second bucket mirrored nightly, and a monthly restore test.

**Remote fetcher (optional).** Run `agent` mode on another machine, if a site refuses the server. It asks the app for fetch work over an authenticated API and uploads results. It holds no state.

**Pipeline:** discover → download → hash → store original → extract text per page → score page quality → OCR failing pages → parse structure → index → link related documents → notify. Every step is an idempotent job that can be re-run from admin.

**Storage layout**
- `originals/<sha256>.<ext>`: untouched, written once
- `text/<sha256>/base.json.gz`: the text of the file; `text/<sha256>/<page>.json.gz`: pages read again by OCR, with word boxes
- `db/app/<generation>/`: Litestream replica of `app.db`. Each new writer starts a generation, so two can never write to one path
- `db/search/<version>.zst`: index snapshots
- `db/lease.json`, `db/marker.json`: writer lease, bucket identity
- `export/<date>/*.parquet`: catalogue export

Files are served through the app or short-lived signed URLs. The bucket stays private.

## 4. Data model

- `sources`: key, enabled, schedule, rate limit, settings, health
- `documents`: kind, title, number, dates (issued, published, effective), authority, law, status, language
- `document_files`: hash, storage key, mime, size, official URL. **One file can serve many documents**, and one notification may have several files (CBIC's copy and the gazette's differ).
- `document_sources`: where each was seen, when, and source-specific ID
- `pages`: text, method, confidence, quality score
- `references`: every citation found, normalised and linked when resolved
- `relations`: amends, supersedes, corrigendum to, issued under, appeals from
- `judgments`: court, bench, parties, case number, date, outcome, sections
- `hsn_codes`, `due_dates`
- `users`, `invites`, `roles`, `sessions`, `saved_searches`, `bookmarks`, `notes`
- `oauth_clients`, `oauth_grants`, `oauth_tokens`, `api_tokens`
- `audit_log`, `settings`
- `embeddings`: chunk, model, vector (in `search.db`; created now, unused until enabled)
- `change_log`: sequence of catalogue changes, used to bring an index snapshot up to date

**De-duplication:** by hash first, then by normalised number + authority + date. The same notification on eGazette and the income tax portal becomes one document with two sources.

## 5. Sources

### 5.1 eGazette (the backbone): discovery solved and tested

Tested on 2 Dec 2026, no CAPTCHA met:

| Need | Method | Result |
|---|---|---|
| **New gazettes** | Home page, postback `lnk_Extra_All` → `RecentUploads.aspx?Category=6`, pages 2–5 via `gvGazetteList` `Page$n` | Latest 100, spanning 30 Nov–2 Dec, with ministry, department, office, subject, part, dates, gazette ID |
| **History** | `SearchMenu.aspx` → `btnPublish` → `SearchPublishDate.aspx` with `txtDateFrom`/`txtDateTo` (`dd-Mon-yyyy`), paged | 4 Nov 2026: 52 gazettes, including the one matched byte for byte earlier. 3 Nov 2020: 31 |
| **File** | `https://egazette.gov.in/WriteReadData/<year>/<number>.pdf` | Direct PDF. 6 of 6 identical to Tax Publishers' copies |

**As built:** the date search is used first, because it lists every gazette of a day; the recent list is the cross-check.

Notes
- Session URLs change, so follow each response's final URL and carry `__VIEWSTATE` forward.
- Poll every 2 hours. The 100-item window covered about 3 days, so nothing is lost unless the app is down longer; then use the date search for the missed days.
- The last number in the gazette ID is the file number. About 30 numbers in the range were not in the list. They include weekly gazettes (278254 is one; its PDF opens). Also read the weekly list (`lnk_Week_All`, not yet tested), and reconcile daily by date search.
- Keep everything's metadata, download only chosen ministries (Finance, Corporate Affairs, Labour, Commerce, Law, RBI, SEBI, IBBI, ICAI; editable in admin). Most daily items are railway land notices.
- Verify the chain to ISRG Root X1 using the bundled intermediates.
- Backfill runs newest to oldest, at a slow rate, pausable from admin.

### 5.2 All sources

| Source | Discovery | Full document | Status |
|---|---|---|---|
| eGazette | 5.1 | PDF | Proven |
| CBIC GST | JSON: `cbic-notification-msts/fetchNotificationByCategory/1000001/<category>`, `cbic-circular-msts/fetchAllCircularsByTaxId/1000001`, `cbic-instruction-msts`, `cbic-order-msts`, rules, forms, acts | `…/download/<id>/ENG` (base64 PDF) | Lists proven; notification PDF proven. Others need their download path |
| CBIC Customs, Excise, Service Tax, HSNS Cess | Same API, tax IDs 1000002, 1000003, 1000004, 100005 | Same | IDs confirmed, lists untested |
| SEBI | Circular and master-circular listing pages (not the RSS, which is mostly enforcement orders) | PDF under `sebi_data/attachdocs` | Proven; list paging untested |
| RBI / FEMA | RSS, notification pages, Master Directions | Page HTML (the PDF link showed a CAPTCHA) | Proven |
| IBBI | Circulars, notifications, orders pages | PDF | Circulars proven |
| Income tax portal | Latest news pages | PDF | Proven. Selective, so a supplement to eGazette |
| DGFT | Notification table | Scanned PDF, OCR | Proven |
| Income tax forms | Portal downloads page | PDF, utilities | Page reads; not built, upload |
| GST Council | Meetings, AAR, AAAR | PDF | Lists proven |
| GSTN advisories | `gst.gov.in/newsandupdates/read/<n>` | JSON behind the page (`fomessage/newsupdates`) | Live |
| Budget | indiabudget.gov.in | PDF | Page has the links |
| HSN / SAC | Official `HSN_SAC.xlsx` | Table | Live, 22,609 codes |
| GST rates | CBIC rates page | Table | CBIC has taken the table down. Rates come from the rate notifications |
| India Code | indiacode.gov.in | Acts | robots.txt answers 500, so not fetched. CBIC's own Acts and rules are read section by section instead |
| High Courts | AWS open dataset (CC-BY-4.0, credit required), tax matters only | PDF | Live (Gujarat checked) |
| Supreme Court | AWS open dataset, sci.gov.in list | PDF | Live |
| ITAT pronouncement lists | Notice board | PDF lists | Proven |
| ITAT orders | Pasted official link or upload | PDF | 3 of 3 direct links opened |
| CESTAT, NCLT, NCLAT | NCLAT pages; others need a person | – | NCLAT live, others CAPTCHA |
| CBDT circulars, MCA circulars | Upload, or official access | PDF | 403 to scripts |
| EPFO, ICAI, Gujarat and Maharashtra GST | Adapters | PDF | Live. ICAI's file server refuses robots, so its files come by upload. RERA and other states: not built |

State GST is many sites. Start with Gujarat and Maharashtra (change to suit your clients), then add more.

### 5.3 Adding sources

```go
type Source interface {
    Info() SourceInfo
    Discover(ctx, Cursor) ([]Item, Cursor, error)   // new items since cursor
    Backfill(ctx, Range) (iter.Seq2[Item, error])
    Fetch(ctx, Item) (*RawDocument, error)          // original bytes + metadata
}
```

- A new source is one file plus a recorded test fixture. It appears in admin, switched **off** until enabled.
- **No-code sources:** admin can add RSS/Atom feeds and simple listing pages (URL, row selector, title, date and link fields) with a live preview.
- **Inbox:** upload, paste an official link, or email a PDF in. The same pipeline handles it, with a "needs review" state and the official URL recorded.
- **Human queue:** items we know exist but cannot fetch (for example a pronounced ITAT case) show a link to the official page and an upload box.

## 6. Reading documents

**Quality check per page:** word count, dictionary hit rate, script mix, odd-character rate. A page that fails goes to OCR.

**The Hindi problem:** gazette text layers give wrong Devanagari (नियम reads as जनर्म). Detect it, index the English half at once, and OCR the Hindi later at low priority.

**Server OCR:** render at 300 dpi, deskew, Tesseract `eng`/`hin`, store words, boxes and confidence so highlights land on the scan. Concurrency and hours set in admin. Originals are never modified.

**When someone opens a page that isn't ready**
1. Show the PDF at once and move its server OCR to the front of the queue.
2. Meanwhile run browser OCR on the visible pages, in a web worker, for reading and find-in-page.
3. Browser results stay on that device. They are **not** indexed, because a user could alter them. The server result replaces them when ready.

**Structure:** type, number, dates, authority, law, sections, parties, "amends/supersedes", tables. Rules first, with low-confidence items listed for admin correction.

## 7. Search

1. **Exact:** `143(2)`, `16(2)(aa)`, `Notification 08/2026`, `G.S.R. 1006(E)`, `ITA 2565/Ahd/2025`, gazette IDs. Normalised and looked up in `references`, shown first.
2. **Full text:** BM25 over title, subject and body, with phrases, prefix, typo tolerance, highlighted snippets and page numbers.
3. **Filters:** law, authority, type, court, bench, date, section, outcome, language, source. Counts shown.
4. **Operators:** quotes, `-word`, `section:73`, `court:itat`, `from:2026-01-01`.
5. **Suggestions** while typing; recent and saved searches.
6. **Tax synonyms:** editable list (ITC = input tax credit, SCN = show cause notice).
7. **Later, one switch:** embeddings through any OpenAI-compatible endpoint or Ollama, stored with `sqlite-vec`, merged with BM25 by reciprocal rank fusion. Others report about 128 ms per query at 100,000 vectors and seconds at a million, so embed document chunks selectively or change the vector index when that day comes.

**Measured on 2 Dec 2026** (this laptop, SQLite FTS5, 100,000 synthetic 250-word pages built from real gazette, ITAT and court text):

| Query | Median |
|---|---|
| `"ITA-51234/Ahd/2025"` | 0.2 ms |
| `margin framework` | 5 ms |
| `"143(2)" AND circular` | 8 ms |
| `company*` | 17 ms |
| `"Central Government" AND notification` | 24 ms |
| `notification` (very common) | 31 ms |

The file was 380 MB, about 3.8 GB per million pages if it scales evenly. The text repeats a small vocabulary, so real results will differ, and common-word queries should grow with size. Answers: separate indexes for statutes and judgments, an index without duplicate text, capped ranking of very common words. **Target:** first results under 100 ms at 500,000 pages.

**Measured again on the index as built** (300,017 synthetic pages, 1.06 GB, built in 34 minutes; ranking + filter counts, median of 7, on a busy laptop): most queries under 100 ms in total; `company*` 70 + 56 ms, `notification` 41 + 40, `the appellant` 60 + 51, `tax -penalty` 217 + 158. 500,000 pages was not measured. On the live library (16,688 pages) a warm search takes 4–14 ms.

## 8. UI

**A quiet desk.** The page is a plain, pale desk with a lot of room. White is kept for what is worked on: the search field, the toolbar and the paper. One line at the top holds the name, a search button and the menu; there is no side menu, except in admin. Black on grey; colour only where it means something, which is near or late (amber and red), replaced (red) and found or highlighted (yellow). In lists every document is one line: a small drawing of its kind, its official number, its name, who issued it. `Ctrl K` (`⌘ K` on a Mac) opens a menu that finds any document or page. Other keys: `/` to search, `j` and `k` through results, Esc to close. Light by default, with dark and black themes. On a phone the menu slides in and each line becomes two. Geist throughout, with Mukta for Devanagari, both self-hosted.

Every page has its own address, and reading and searching work without JavaScript. Browsers that can fetch a page ahead do so while the pointer rests on its link (`static/ahead.json`).

- **Home:** one question and one search box, then two short lists: what is due next and what is new. What changed in saved documents and searches comes first when there is any.
- **Search:** the words, a row of filters, then results with the passage that matched.
- **Document:** the original, its clean text, or both. A line at the top says when a later document replaces or amends it, with a link to see what changed. Notes, connected documents and the details are beside it.
- **Law:** a page for each subject, by month; Act → section → every notification, circular, ruling and judgment touching it, with the sections before and after.
- **Compare:** two versions of a rule side by side.
- **Calendar:** due dates with extensions linked to the notification that granted them.
- **HSN / SAC lookup.**
- **Sources page:** public list of what is covered, how fresh, and what is missing. Honest gaps.
- **Alerts:** per saved search, by email digest, webhook, or **RSS**, so the feed reader can subscribe.

Accessibility: WCAG AA contrast, full keyboard use, real headings, reduced motion respected.

## 9. Login and roles

Providers are **added in the admin panel**, not fixed in code. Each has a type, name, icon, client ID, secret, allowed domains and default role, with a "test sign-in" button. Secrets are encrypted in `app.db` with `SECRET_KEY` and never shown again.

| Type | Details |
|---|---|
| **Mailcow** (first) | Plain OAuth2, not OIDC in what I found. `https://<host>/oauth/authorize`, `/oauth/token`, `/oauth/profile`, **scope exactly `profile`**. Profile returns `email`, `username`, `full_name`, `active`. Create the client in Mailcow under System > Configuration > Access > OAuth2 Apps. Always send `state`; PKCE support unconfirmed. Refuse inactive mailboxes. |
| Microsoft, Google | OIDC presets: choose, paste ID and secret. For Microsoft, restrict to your tenant. |
| Other | Any OIDC issuer, or generic OAuth2 with custom URLs and field names |

- Accounts are keyed by provider plus its user ID. Same email on two providers is linked only by an admin, or by the signed-in user confirming both.
- First sign-in needs an invite or an allowed email domain. Open sign-up is a setting, off by default.
- Roles: reader, editor (fix metadata, upload), admin.
- **Break-glass admin** from `ADMIN_USERNAME` and `ADMIN_PASSWORD_HASH`. Works with no provider set up, so it is how you configure the first one. Rate limited and logged.
- Optional public read mode. Secure cookies, CSRF protection, strict CSP, login limits.

## 10. Admin

| Area | Controls |
|---|---|
| Sources | Enable, schedule, rate limit, ministries/categories, run now, backfill range, pause, last error, items per day, "nothing new for N days" warning |
| Documents | Edit metadata, merge duplicates, re-fetch, re-parse, hide, upload, relations |
| OCR | Queue, priority, concurrency, hours, confidence, low-quality pages, re-run |
| Search | Reindex, synonyms, slow queries, zero-result queries |
| Embeddings | Enable, provider, model, progress, cost estimate |
| Login | Add, test, order and disable sign-in providers |
| Users | Invites, roles, disable, sessions, allowed domains |
| MCP | Connected apps, grants, scopes, revoke, usage |
| Storage | Bucket test, usage, **sync intervals, Sync now,** last sync, unsynced changes, lease holder, last snapshot, mirror status, orphan check, restore test, Parquet export |
| Alerts | SMTP, webhooks, test send |
| System | Job queue, logs, audit log, versions, feature switches |

Settings order: environment variable → admin value → default. The environment holds only what is needed to start (bucket, `SECRET_KEY`, admin login). Other secrets can be set in admin, encrypted, and are never displayed. **Losing `SECRET_KEY` means re-entering them**, so keep a copy outside the server.

## 11. MCP

**Endpoint:** `/mcp`, Streamable HTTP, read-only.

| Tool | Purpose |
|---|---|
| `search` | Exact shape ChatGPT expects: `query` → `results[{id,title,url}]` |
| `fetch` | `id` → `{id,title,text,url,metadata}` |
| `search_documents` | Full filters, snippets, page numbers |
| `get_pages` | Text of given pages, with method and confidence |
| `find_by_reference` | Notification, section, case or gazette number |
| `related_documents` | Amendments, citations, versions |
| `list_changes` | New or amended since a date, by law |
| `due_dates`, `hsn_lookup`, `list_sources` | Reference data |

Every result carries the official URL and page for citation. Tools declare output schemas and read-only hints. Document text is returned as data, with a reminder that it is not instructions.

**Auth: built-in OAuth 2.1 server**, reusing the app login and a consent screen.

- `/.well-known/oauth-protected-resource`, listing one authorization server; `/.well-known/oauth-authorization-server`
- Authorization code + PKCE `S256`; `resource` parameter bound into the token `aud`; `iss` returned on every authorization response; 401 with `WWW-Authenticate: Bearer resource_metadata=…`
- **Client registration, all three ways:** Client ID Metadata Documents (CIMD, preferred), Dynamic Client Registration (DCR, deprecated in the spec but Open WebUI's "OAuth 2.1" mode uses it), and static clients made in admin
- Short access tokens, rotating refresh tokens, revocation, scopes `library:read` and, separately, `notes:read`
- Personal tokens for Open WebUI bearer mode, scripts and Claude Code
- CIMD documents are fetched with SSRF protection: HTTPS only, public addresses, size and time limits

| Client | Callback | Notes |
|---|---|---|
| Claude (hosted) | `https://claude.ai/api/mcp/auth_callback` | Server must be on the public internet |
| Claude Code | Loopback, any port | |
| ChatGPT | `https://chatgpt.com/connector_platform_oauth_redirect` when `iss` is supported, else the per-app URL it shows | CIMD preferred |
| Open WebUI | Sent through DCR or copied from its settings | Streamable HTTP; URL reachable from its backend |

Client behaviour here comes from [OpenAI](https://developers.openai.com/plugins/build/auth), [Claude](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp), [Open WebUI](https://docs.openwebui.com/features/extensibility/mcp/) and the [MCP spec](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization). Not tested yet. Re-read when building and test each client for real.

OAuth library: `ory/fosite`'s last release found was Dec 2024, so compare it with a small implementation on the Go SDK's auth helpers before choosing.

## 12. Client notices (private, off by default)

Separate module, schema, bucket prefix and encryption key. It can only be enabled on an instance with public mode off. Never included in search, RSS, backups meant for sharing, or MCP unless separately granted.

- Client register (GSTIN, consent, staff access), notice inbox by upload or email, parsing of type, section, period, demand and due date, reminders, reply and proof of filing, links to the law.
- **No stored GST passwords and no unattended login.** GSTN's policy reportedly bars scraping.
- A connector interface for a GSP with OTP consent, built only once a GSP confirms its API returns notices.
- Own SQLite file and replica, per-client keys, 2FA required, every view and download logged.

## 13. Deployment

- **Dockerfile:** multi-stage; `debian-slim` runtime with Poppler, Tesseract `eng`+`hin`, fonts; non-root; healthcheck.
- **docker-compose.yml** for Coolify: **one service, one cache volume that may be lost**. An override file publishes ports locally and adds a small S3 server (versitygw; MinIO no longer publishes images).
- Migrations run when the writer lease is held. Graceful shutdown. `/healthz`, `/readyz`, Prometheus `/metrics` (admin only).
- **Backups:** Litestream history for point-in-time restore, optional mirror bucket, monthly automatic restore test.

```
BASE_URL=            LISTEN_ADDR=:8080     MODE=app|agent
SECRET_KEY=          TRUSTED_PROXIES=      CACHE_DIR=/cache   DB_DIR=/live
STORAGE_DRIVER=s3|local   S3_ENDPOINT=   S3_REGION=auto   S3_BUCKET=
S3_ACCESS_KEY=   S3_SECRET_KEY=   S3_PATH_STYLE=true   S3_PREFIX=
MIRROR_S3_*=     (optional second bucket)
ADMIN_USERNAME=  ADMIN_PASSWORD_HASH=  (or ADMIN_PASSWORD=)
OCR_WORKERS=2    FETCH_USER_AGENT=   NOTICES_ENABLED=false
AGENT_URL=       AGENT_TOKEN=          (agent mode only)
```

Everything else (sign-in providers, SMTP, sources, embeddings) is set in admin, and can be overridden by environment variables.

**Server location:** Coolify is in Mumbai, so foreign-IP blocking is not expected. A data-centre address can still be treated differently from the home/office network these tests ran on, so the first deploy includes a **source check** page that tries every source from the server. If one refuses, the optional `agent` can fetch it from another machine in India, only where that site permits it.

## 14. Quality

- Each source has recorded fixtures, a parser test, and a live check run by hand (`make live SOURCE=egazette`).
- **Drift alarm:** a source that returns nothing, or rows missing key fields, turns red in admin instead of failing silently.
- Golden set: 110 real documents and 51 queries with expected positions, part of `make check`.
- OCR test set: 10 English and 5 Hindi pages whose text is known, made to look scanned (the library held only five Hindi pages with a trustworthy text layer). On 2 Dec 2026: 0.6% of characters wrong in English, 10.9% in Hindi (2% to 19% by page).
- OAuth tests: PKCE, audience, redirect matching, token reuse, SSRF.
- **Statelessness test:** kill the container mid-write, delete its disk, start again; compare every table, allowing only changes newer than the last sync to be missing. Repeat at 1 second, 5 minutes and 1 day, and confirm a clean stop loses nothing at any of them. Also two containers starting at once, a lost lease, a missing bucket and a corrupt replica.
- Security: sanitised HTML, PDFs and images processed with size, page and time limits in a separate low-privilege process.
- `make check` locally. No CI, as you prefer.

## 15. Build order: one release, incremental commits

Everything is built, in this order, each step a working commit set.

| # | Milestone | Done when |
|---|---|---|
| 0 | Create the private repo, add this plan | Pushed |
| 1 | Config, storage drivers, SQLite + Litestream, lease, restore, jobs, Dockerfile, compose, **source check page** | Source results from Mumbai recorded; **kill-and-restore test passes on R2** (loss never exceeds the sync interval), rolling deploy on Coolify loses nothing |
| 2 | **Search benchmark** on real documents, up to 1M pages | Numbers recorded, index layout chosen |
| 3 | Pipeline, eGazette discovery, files, backfill | New gazettes arrive unattended for a week |
| 4 | CBIC, SEBI, IBBI, RBI, income tax portal, DGFT, with de-duplication | Each has fixtures and a live check |
| 5 | Text quality, server OCR, Hindi handling | Golden scans pass |
| 6 | References, relations, search, filters, suggestions | Golden queries pass, speed measured |
| 7 | UI: home, search, document, law, themes, mobile | Usable daily |
| 8 | Browser OCR | Works on a page not yet processed |
| 9 | Env admin, sign-in providers (Mailcow first, then Microsoft, Google), roles, full admin panel | Real Mailcow login; every switch in section 10 works |
| 10 | MCP and OAuth | Real tests with Claude, ChatGPT and Open WebUI |
| 11 | AAR/AAAR, GST Council, GSTN advisories, HSN, rates, forms, budget | Live |
| 12 | High Court and Supreme Court tax judgments, ITAT lists, human queue | Backfill running |
| 13 | India Code, act–section pages, compare, due dates | Live |
| 14 | Alerts, RSS out, digest, notes, saved searches | Live |
| 15 | No-code sources, state GST, EPFO, ICAI | First two states live |
| 16 | Client notices module (off) | Private instance test |
| 17 | Embeddings (off), hybrid search | Switch on and compare |
| 18 | Mirror bucket, Parquet export, restore test, docs, screenshots, licence | README complete; you decide when to go public |

**Where it stands (2 Dec 2026).** Everything above is built, with these exceptions.

| Still to do | Why |
|---|---|
| Kill-and-restore on R2, rolling deploy on Coolify, source check from Mumbai (1) | Needs the server and bucket. Tested here against a local S3 server |
| New gazettes unattended for a week (3) | Needs a running instance |
| Real Mailcow sign-in (9) | Needs the client ID and secret |
| Real Claude, ChatGPT and Open WebUI connections (10) | Needs a public address. The OAuth flow itself is tested |
| Embeddings compared with plain search (17) | Needs an embeddings service. The vector search is tested, the API calls are not |
| SEBI history | Its lists give the newest 25 each; older ones are not fetched |
| Document dates on Maharashtra circulars | Some portal dates disagree with the paper; the portal's date is kept |
| Licence, and going public (18) | Yours to decide |

## 16. Main risks

| Risk | Answer |
|---|---|
| A site changes layout or blocks us | Drift alarm, isolated adapters, inbox upload |
| eGazette session forms are fragile | Date search, daily reconcile, direct file URL |
| Judgments dwarf everything | Keep tax matters only, separate index file |
| SQLite outgrown (more than one writer needed, or search too slow past ~1M pages) | Storage and search sit behind Go interfaces; move to managed Postgres + pgvector. The app stays stateless |
| Two writers at once | Lease, read-only follower, tests in section 14 |
| Large index slows cold starts | Serve from catalogue while it downloads; cache volume |
| Bucket lost | Versioning, mirror bucket, Parquet export |
| Tax matters hard to pick from 17.8M judgments | Case type and party rules, measured on a labelled sample |
| Wrong text read from bad scans | Confidence shown, original always beside it |
| AI quotes the wrong thing | Page citations, official links, text marked by method |
| Copyright | Originals only; check s. 52(1)(q) and each site's terms before publishing a public corpus; credit the CC-BY datasets |

## 17. Decisions for you

1. **Name** (Vidhikosh is a placeholder). **Licence** can wait until it goes public (AGPL-3.0 keeps hosted forks open; Apache-2.0 allows easy commercial reuse).
2. **Public library or sign-in only?** Default: sign-in only.
3. **Which states** first for GST? Default: Gujarat, Maharashtra.
4. **Bucket:** R2 assumed (documented conditional writes). Tell me if it will be B2.
5. **History:** how far back? Default: 2017 for GST, 2015 for gazettes, judgments from 2010.
6. **Include the client notices module** in this repo? Default: yes, off.
