-- Cloud backups: when they run, and the key that encrypts them.
ALTER TABLE s3_backup
  ADD COLUMN schedule   VARCHAR(16) NOT NULL DEFAULT 'daily', -- daily | continuous (enabled=0: off)
  ADD COLUMN daily_at   SMALLINT    NOT NULL DEFAULT 120,     -- minutes after midnight, server time
  ADD COLUMN backup_key VARCHAR(64) NOT NULL DEFAULT '';      -- grouped, like a recovery key
