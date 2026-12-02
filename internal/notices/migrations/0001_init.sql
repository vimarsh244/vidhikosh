-- Client data. Names, numbers and text are encrypted with a key per client;
-- only what must be sorted or counted is kept plain.
CREATE TABLE clients (
  id INTEGER PRIMARY KEY,
  key_sealed TEXT NOT NULL,            -- the client's own key, sealed
  body TEXT NOT NULL,                  -- encrypted JSON: name, GSTIN, PAN, email, phone, note
  consent_on TEXT NOT NULL DEFAULT '',
  archived INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE staff (
  client_id INTEGER NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
  user_id INTEGER NOT NULL,
  PRIMARY KEY (client_id, user_id)
);
CREATE INDEX staff_user ON staff(user_id);
CREATE TABLE notices (
  id INTEGER PRIMARY KEY,
  client_id INTEGER NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
  body TEXT NOT NULL,                  -- encrypted JSON
  law TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  issued_on TEXT NOT NULL DEFAULT '',
  due_on TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'open', -- open | replied | hearing | closed
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX notices_client ON notices(client_id);
CREATE INDEX notices_due ON notices(status, due_on);
CREATE TABLE files (
  id INTEGER PRIMARY KEY,
  notice_id INTEGER NOT NULL REFERENCES notices(id) ON DELETE CASCADE,
  role TEXT NOT NULL,                  -- notice | reply | proof | order | other
  body TEXT NOT NULL,                  -- encrypted JSON: name, mime, text
  object TEXT NOT NULL,                -- key in the bucket
  size INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX files_notice ON files(notice_id);
CREATE TABLE events (
  id INTEGER PRIMARY KEY,
  at INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  actor TEXT NOT NULL,
  client_id INTEGER NOT NULL DEFAULT 0,
  notice_id INTEGER NOT NULL DEFAULT 0,
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX events_client ON events(client_id, at);
CREATE TABLE reminders (
  notice_id INTEGER NOT NULL REFERENCES notices(id) ON DELETE CASCADE,
  days INTEGER NOT NULL,
  due_on TEXT NOT NULL,
  at INTEGER NOT NULL,
  PRIMARY KEY (notice_id, days, due_on)
);
CREATE TABLE second_factors (
  user_id INTEGER PRIMARY KEY,
  secret TEXT NOT NULL,                -- sealed
  confirmed INTEGER NOT NULL DEFAULT 0,
  last_step INTEGER NOT NULL DEFAULT 0,
  recovery TEXT NOT NULL DEFAULT '[]', -- digests
  created_at INTEGER NOT NULL
);
