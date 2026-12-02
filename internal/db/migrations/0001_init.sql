-- Times are unix seconds (UTC). Document dates are ISO text (YYYY-MM-DD).

CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  secret INTEGER NOT NULL DEFAULT 0,   -- value is encrypted with SECRET_KEY
  updated_at INTEGER NOT NULL
);

CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY,
  at INTEGER NOT NULL,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_at ON audit_log(at);

CREATE TABLE jobs (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  key TEXT NOT NULL DEFAULT '',        -- at most one live job per kind+key
  payload TEXT NOT NULL DEFAULT '{}',
  priority INTEGER NOT NULL DEFAULT 0, -- higher first
  state TEXT NOT NULL DEFAULT 'queued',-- queued | running | done | failed
  attempts INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 5,
  run_at INTEGER NOT NULL,
  started_at INTEGER,
  finished_at INTEGER,
  error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX jobs_claim ON jobs(kind, state, priority DESC, run_at, id);
CREATE UNIQUE INDEX jobs_live ON jobs(kind, key) WHERE key<>'' AND state IN ('queued','running');

CREATE TABLE sources (
  key TEXT PRIMARY KEY,
  kind TEXT NOT NULL DEFAULT 'builtin', -- builtin | feed | listing
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0,
  schedule_minutes INTEGER NOT NULL,
  delay_ms INTEGER NOT NULL,
  config TEXT NOT NULL DEFAULT '{}',
  cursor TEXT NOT NULL DEFAULT '',
  backfill TEXT NOT NULL DEFAULT '{}',
  last_run_at INTEGER,
  last_ok_at INTEGER,
  last_new_at INTEGER,
  last_error TEXT NOT NULL DEFAULT '',
  last_count INTEGER NOT NULL DEFAULT 0,
  alarm TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE source_runs (
  id INTEGER PRIMARY KEY,
  source TEXT NOT NULL,
  mode TEXT NOT NULL,                  -- discover | backfill | check
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  found INTEGER NOT NULL DEFAULT 0,
  added INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX source_runs_source ON source_runs(source, started_at);
CREATE TABLE source_checks (
  key TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  url TEXT NOT NULL,
  ok INTEGER NOT NULL,
  status INTEGER NOT NULL DEFAULT 0,
  bytes INTEGER NOT NULL DEFAULT 0,
  ms INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT '',
  checked_at INTEGER NOT NULL
);

CREATE TABLE documents (
  id INTEGER PRIMARY KEY,
  slug TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL,                  -- notification | circular | order | act | rule | form | judgment | gazette | ...
  title TEXT NOT NULL,
  number TEXT NOT NULL DEFAULT '',
  number_norm TEXT NOT NULL DEFAULT '',
  authority TEXT NOT NULL DEFAULT '',
  department TEXT NOT NULL DEFAULT '',
  law TEXT NOT NULL DEFAULT '',        -- gst | income-tax | customs | ...
  issued_on TEXT NOT NULL DEFAULT '',
  published_on TEXT NOT NULL DEFAULT '',
  effective_on TEXT NOT NULL DEFAULT '',
  date TEXT NOT NULL DEFAULT '',       -- the date used for sorting
  status TEXT NOT NULL DEFAULT 'active',
  language TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  meta TEXT NOT NULL DEFAULT '{}',
  primary_source TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'listed',-- listed | fetching | ready | failed | review | skipped
  hidden INTEGER NOT NULL DEFAULT 0,
  edited INTEGER NOT NULL DEFAULT 0,   -- a person corrected the metadata
  page_count INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX documents_date ON documents(date DESC, id DESC);
CREATE INDEX documents_law ON documents(law, date DESC);
CREATE INDEX documents_kind ON documents(kind, date DESC);
CREATE INDEX documents_number ON documents(number_norm, authority) WHERE number_norm<>'';
CREATE INDEX documents_state ON documents(state);
CREATE INDEX documents_created ON documents(created_at);

CREATE TABLE files (
  sha256 TEXT PRIMARY KEY,
  storage_key TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  page_count INTEGER NOT NULL DEFAULT 0,
  text_state TEXT NOT NULL DEFAULT 'pending', -- pending | ready | ocr | failed
  fetched_at INTEGER NOT NULL
);
CREATE TABLE document_files (
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  sha256 TEXT NOT NULL REFERENCES files(sha256),
  url TEXT NOT NULL DEFAULT '',
  label TEXT NOT NULL DEFAULT '',
  position INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (document_id, sha256)
);
CREATE INDEX document_files_sha ON document_files(sha256);
CREATE TABLE document_sources (
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  source TEXT NOT NULL,
  source_id TEXT NOT NULL,
  page_url TEXT NOT NULL DEFAULT '',
  file_url TEXT NOT NULL DEFAULT '',
  first_seen INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  raw TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY (source, source_id)
);
CREATE INDEX document_sources_doc ON document_sources(document_id);

CREATE TABLE pages (
  sha256 TEXT NOT NULL REFERENCES files(sha256) ON DELETE CASCADE,
  page INTEGER NOT NULL,
  method TEXT NOT NULL,                -- text | ocr | none
  confidence REAL NOT NULL DEFAULT 0,
  quality REAL NOT NULL DEFAULT 0,
  words INTEGER NOT NULL DEFAULT 0,
  language TEXT NOT NULL DEFAULT '',
  needs_ocr INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (sha256, page)
) WITHOUT ROWID;
CREATE INDEX pages_ocr ON pages(needs_ocr) WHERE needs_ocr=1;
CREATE INDEX pages_low ON pages(method, confidence);

CREATE TABLE refs (
  id INTEGER PRIMARY KEY,
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,                  -- section | rule | notification | circular | gsr | so | case | act | gazette
  norm TEXT NOT NULL,
  raw TEXT NOT NULL,
  law TEXT NOT NULL DEFAULT '',
  page INTEGER NOT NULL DEFAULT 0,
  own INTEGER NOT NULL DEFAULT 0,      -- this is the document's own number
  target_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
  count INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX refs_doc ON refs(document_id);
CREATE INDEX refs_norm ON refs(norm, kind);
CREATE INDEX refs_target ON refs(target_id) WHERE target_id IS NOT NULL;

CREATE TABLE relations (
  from_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  to_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,                  -- amends | supersedes | rescinds | corrigendum | issued-under | appeal-from | extends | cites
  confidence REAL NOT NULL DEFAULT 1,
  origin TEXT NOT NULL DEFAULT 'auto', -- auto | person
  PRIMARY KEY (from_id, to_id, kind)
);
CREATE INDEX relations_to ON relations(to_id);

CREATE TABLE judgments (
  document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
  court TEXT NOT NULL,
  bench TEXT NOT NULL DEFAULT '',
  case_number TEXT NOT NULL DEFAULT '',
  petitioner TEXT NOT NULL DEFAULT '',
  respondent TEXT NOT NULL DEFAULT '',
  judges TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT '',
  cnr TEXT NOT NULL DEFAULT ''
);
CREATE INDEX judgments_court ON judgments(court, bench);

CREATE TABLE human_queue (
  id INTEGER PRIMARY KEY,
  source TEXT NOT NULL,
  source_id TEXT NOT NULL,
  title TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  official_url TEXT NOT NULL DEFAULT '',
  date TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'open',  -- open | done | ignored
  document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (source, source_id)
);

CREATE TABLE hsn_codes (
  code TEXT NOT NULL,
  type TEXT NOT NULL,                  -- HSN | SAC
  description TEXT NOT NULL,
  PRIMARY KEY (type, code)
) WITHOUT ROWID;
CREATE TABLE gst_rates (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,                  -- goods | services
  heading TEXT NOT NULL,
  description TEXT NOT NULL,
  rate TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX gst_rates_heading ON gst_rates(heading);
CREATE TABLE due_dates (
  id INTEGER PRIMARY KEY,
  due_on TEXT NOT NULL,
  law TEXT NOT NULL,
  title TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  original_due_on TEXT NOT NULL DEFAULT '',
  document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
  origin TEXT NOT NULL DEFAULT 'rule', -- rule | person | document
  rule_key TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX due_dates_on ON due_dates(due_on);
CREATE UNIQUE INDEX due_dates_rule ON due_dates(rule_key) WHERE rule_key<>'';

CREATE TABLE acts (
  id INTEGER PRIMARY KEY,
  slug TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  short TEXT NOT NULL,
  law TEXT NOT NULL,
  number TEXT NOT NULL DEFAULT '',
  year TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'act',    -- act | rules
  url TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE provisions (
  id INTEGER PRIMARY KEY,
  act_id INTEGER NOT NULL REFERENCES acts(id) ON DELETE CASCADE,
  number TEXT NOT NULL,
  heading TEXT NOT NULL DEFAULT '',
  chapter TEXT NOT NULL DEFAULT '',
  position INTEGER NOT NULL,
  current_version INTEGER,
  UNIQUE (act_id, number)
);
CREATE TABLE provision_versions (
  id INTEGER PRIMARY KEY,
  provision_id INTEGER NOT NULL REFERENCES provisions(id) ON DELETE CASCADE,
  body TEXT NOT NULL,
  hash TEXT NOT NULL,
  document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
  seen_on TEXT NOT NULL,
  UNIQUE (provision_id, hash)
);

CREATE TABLE users (
  id INTEGER PRIMARY KEY,
  email TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  role TEXT NOT NULL DEFAULT 'reader', -- reader | editor | admin
  disabled INTEGER NOT NULL DEFAULT 0,
  prefs TEXT NOT NULL DEFAULT '{}',
  feed_token TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_seen INTEGER
);
CREATE INDEX users_email ON users(email);
CREATE TABLE identities (
  provider INTEGER NOT NULL REFERENCES login_providers(id) ON DELETE CASCADE,
  subject TEXT NOT NULL,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  email TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  PRIMARY KEY (provider, subject)
);
CREATE TABLE login_providers (
  id INTEGER PRIMARY KEY,
  type TEXT NOT NULL,                  -- mailcow | google | microsoft | oidc | oauth2
  name TEXT NOT NULL,
  icon TEXT NOT NULL DEFAULT '',
  client_id TEXT NOT NULL,
  client_secret TEXT NOT NULL,         -- encrypted
  config TEXT NOT NULL DEFAULT '{}',
  allowed_domains TEXT NOT NULL DEFAULT '',
  default_role TEXT NOT NULL DEFAULT 'reader',
  enabled INTEGER NOT NULL DEFAULT 1,
  position INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE invites (
  id INTEGER PRIMARY KEY,
  email TEXT NOT NULL UNIQUE,
  role TEXT NOT NULL DEFAULT 'reader',
  invited_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  accepted_at INTEGER
);
CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY,
  user_id INTEGER REFERENCES users(id) ON DELETE CASCADE, -- NULL: break-glass admin
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  ip TEXT NOT NULL DEFAULT '',
  agent TEXT NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE saved_searches (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  query TEXT NOT NULL,
  email INTEGER NOT NULL DEFAULT 0,
  webhook TEXT NOT NULL DEFAULT '',
  last_doc INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE bookmarks (
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, document_id)
);
CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page INTEGER NOT NULL DEFAULT 0,
  quote TEXT NOT NULL DEFAULT '',
  body TEXT NOT NULL DEFAULT '',
  colour TEXT NOT NULL DEFAULT 'yellow',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX notes_doc ON notes(document_id, user_id);
CREATE TABLE search_history (
  id INTEGER PRIMARY KEY,
  user_id INTEGER,
  query TEXT NOT NULL,
  results INTEGER NOT NULL,
  ms REAL NOT NULL,
  at INTEGER NOT NULL
);
CREATE INDEX search_history_user ON search_history(user_id, at);
CREATE INDEX search_history_zero ON search_history(results, at);
CREATE TABLE synonyms (
  id INTEGER PRIMARY KEY,
  term TEXT NOT NULL UNIQUE,
  expansions TEXT NOT NULL             -- comma separated
);

CREATE TABLE oauth_clients (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL,                  -- static | dcr | cimd
  secret_hash TEXT NOT NULL DEFAULT '',
  redirect_uris TEXT NOT NULL,         -- JSON array
  metadata TEXT NOT NULL DEFAULT '{}',
  disabled INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  last_used INTEGER
);
CREATE TABLE oauth_grants (
  id INTEGER PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  scope TEXT NOT NULL,
  resource TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  revoked_at INTEGER,
  last_used INTEGER,
  calls INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX oauth_grants_user ON oauth_grants(user_id);
CREATE TABLE oauth_codes (
  code_hash TEXT PRIMARY KEY,
  grant_id INTEGER NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  redirect_uri TEXT NOT NULL,
  challenge TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at INTEGER
);
CREATE TABLE oauth_tokens (
  token_hash TEXT PRIMARY KEY,
  kind TEXT NOT NULL,                  -- access | refresh
  grant_id INTEGER NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL,
  used_at INTEGER                      -- refresh tokens: set when rotated
);
CREATE INDEX oauth_tokens_grant ON oauth_tokens(grant_id);
CREATE TABLE api_tokens (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  scope TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_used INTEGER,
  calls INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE alerts_sent (
  saved_search_id INTEGER NOT NULL REFERENCES saved_searches(id) ON DELETE CASCADE,
  document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  channel TEXT NOT NULL,               -- email | webhook
  at INTEGER NOT NULL,
  PRIMARY KEY (saved_search_id, document_id, channel)
);

-- Sequence of catalogue changes; brings a search snapshot up to date.
CREATE TABLE change_log (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  document_id INTEGER NOT NULL,
  at INTEGER NOT NULL
);
CREATE INDEX change_log_at ON change_log(at);
