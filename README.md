# Vidhikosh

A self-hosted library of Indian tax and regulatory documents, built from the official originals.

It fetches notifications, circulars, gazettes, rulings and judgments straight from government sites, keeps the real PDF, reads it (with OCR where needed), makes it searchable in milliseconds, and serves it to people in a browser and to AI apps through MCP.

> Private while it is being built and tested. The design and what is left are in [PLAN.md](PLAN.md).

One search box on a quiet page. A document opens as paper on a plain desk, and Ctrl K finds anything.

![Home, with the next due dates and the newest documents](docs/screenshots/home.png)
![Search](docs/screenshots/search.png)
![Document](docs/screenshots/document.png)
![What changed between two notifications](docs/screenshots/compare.png)
![Sources in admin, dark](docs/screenshots/admin-dark.png)

<p><img src="docs/screenshots/phone.png" width="280" alt="Home on a phone"> <img src="docs/screenshots/phone-document.png" width="280" alt="A document on a phone"></p>

## What it does

- **Originals.** Every document keeps its official address, SHA-256, fetch time and the untouched file. The same notification on two sites becomes one document with two sources.
- **Reading.** Page by page: the PDF's own text where it is good, Tesseract (English and Hindi) where it is not. Broken Hindi text layers in gazettes are detected and read again from the image. A page you open before its turn is read on your device meanwhile.
- **Search.** Numbers, sections and cases first (`143(2)`, `08/2026-Central Tax`, `G.S.R. 1006(E)`, `ITA 2565/Ahd/2025`), then ranked full text with filters, operators, synonyms and spelling help. Optional embeddings from any OpenAI-compatible service.
- **Connections.** What a document amends, supersedes or cites, and what cites it. Act → section → every document touching it. Compare two versions.
- **Work.** Due dates with extensions, HSN and SAC, notes and highlights, saved searches by email, webhook or RSS.
- **MCP.** A read-only server with its own OAuth 2.1 (PKCE, client ID metadata documents, dynamic registration, static clients) for Claude, ChatGPT and Open WebUI.
- **Admin.** Sources, OCR, sign-in, users, MCP, storage, mail: all in the app.
- **Client notices**, a separate private module, off by default.

## Rules it keeps

Official originals only. robots.txt respected, an honest user agent, one slow request at a time per site, TLS always verified. No CAPTCHA solving and no working around a refusal: such documents go through the inbox, by upload or email.

## Run it

Try it on your machine:

```sh
make run            # http://localhost:8080, admin / admin-local, nothing leaves this machine
```

Needs Go, `poppler-utils`, and `tesseract-ocr` with `eng` and `hin` (and `antiword` for old Word files). Or with Docker and a small S3 server beside it:

```sh
docker compose -f docker-compose.yml -f docker-compose.local.yml up --build
```

### On Coolify

1. Create a bucket (R2 or any S3 service that supports conditional writes) and a key for it.
2. Add a **Docker Compose** resource from this repository.
3. Set the variables in [.env.example](.env.example). Make `SECRET_KEY` with `openssl rand -hex 32` and keep a copy elsewhere: it encrypts the stored secrets.
4. Give the service a domain on port 8080 and deploy. The compose file makes one volume, a cache that only speeds up the next start.
5. Sign in as the environment admin. Run **Admin → Sources → Source check** from the server, turn on the sources you want, then add a sign-in provider (Mailcow, Google, Microsoft, or any OIDC issuer).

The container is disposable: files, the database and the search index live in the bucket. The database is synced on the interval set in **Admin → Storage** (1 minute unless changed) and always on a clean stop. A hard crash can lose at most one interval.

The compose file keeps the live database (`DB_DIR=/live`) and the search index in memory, so a busy disk does not slow down saving or searching. With 70,000 documents that is about 1.5 GB. If the server is short of memory, remove `DB_DIR`, `tmpfs` and `ulimits` from the compose file: everything then works from the disk.

Coolify stops the old container of a compose resource before it starts the new one, so each deploy is a short outage.

### Mailcow

In Mailcow, **System → Configuration → Access → OAuth2 Apps**, add an app with the callback `https://your-address/auth/<id>/callback` (shown in admin after saving the provider). The scope is `profile`.

### AI apps

Add `https://your-address/mcp` as a connector and sign in when asked. For Open WebUI use its OAuth 2.1 mode, or a personal token from **Account**.

## Sources

All are off until turned on in admin.

| Source | Brings |
|---|---|
| Gazette of India | Every gazette's details, full PDFs of the chosen ministries |
| CBIC: GST, Customs, Excise, Service Tax | Notifications, circulars, instructions, orders, forms |
| CBIC: Acts and rules | CGST, IGST, UTGST, Customs, Tariff and Excise Acts, CGST Rules, section by section, with versions |
| Income Tax portal, RBI, SEBI, IBBI, DGFT, EPFO, ICAI, Union Budget | Notifications, circulars, directions, notices |
| GST Council | Agendas, minutes, advance and appellate rulings |
| GSTN | Advisories |
| Gujarat GST, Maharashtra GST | Circulars |
| Supreme Court, High Courts, NCLAT | Latest orders; tax judgments from the open datasets (CC BY 4.0, credited) |
| ITAT | Pronouncement lists; each case is listed for a person to fetch |
| HSN and SAC | The official code list |

Not automatic, because the site refuses scripts or uses a CAPTCHA: CBDT circulars on incometaxindia.gov.in, MCA, ITAT orders, CESTAT, NCLT. Add those through the inbox. The **Sources** page in the app says what each source misses.

You can add RSS feeds and simple listing pages in admin without code.

## Work on it

```sh
make check                      # formatting, vet, tests
make live SOURCE=egazette       # one run against the real site, storing nothing
```

`make check` includes a golden set (110 real documents, 51 queries) and an OCR error-rate test. The Hindi half of the latter needs Tesseract's Hindi data.

Go, SQLite with FTS5, Litestream, server-rendered pages, a little JavaScript. No Node. Fonts: Geist by Vercel and Basement Studio and, for Devanagari, Mukta by Ek Type, under the SIL Open Font License.
