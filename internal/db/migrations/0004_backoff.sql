-- How many runs of a source failed in a row, and when to try it next.
ALTER TABLE sources ADD COLUMN failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sources ADD COLUMN retry_at INTEGER NOT NULL DEFAULT 0;
UPDATE sources SET failures=1 WHERE last_error<>'';
