-- Where the daily backups to S3 storage go: one row (id 1), or none when not
-- set up. Database backups leave this row out, because it holds a secret.
CREATE TABLE s3_backup (
  id         TINYINT       PRIMARY KEY,
  enabled    BOOLEAN       NOT NULL,
  endpoint   VARCHAR(255)  NOT NULL, -- URL, e.g. https://s3.eu-central-003.backblazeb2.com
  region     VARCHAR(64)   NOT NULL,
  bucket     VARCHAR(64)   NOT NULL,
  folder     VARCHAR(255)  NOT NULL, -- key prefix of everything this server stores
  access_key VARCHAR(255)  NOT NULL,
  secret_key VARCHAR(255)  NOT NULL,
  keep_count INT           NOT NULL, -- snapshots to keep
  limit_gb   DOUBLE        NOT NULL, -- most to store, in 10^9 bytes; 0 = no limit
  last_ok    DATETIME(3)   NULL,     -- start of the last backup that succeeded
  state      MEDIUMTEXT    NOT NULL  -- JSON: what is in the bucket since then
);
