-- Compression: clients compress content with zstd before they encrypt it.
-- compression: 0 = not checked yet (uploaded before compression; a client
-- converts it), 1 = zstd, 2 = stored uncompressed (it did not shrink).
ALTER TABLE files ADD COLUMN compression TINYINT NOT NULL DEFAULT 0;
ALTER TABLE file_versions ADD COLUMN compression TINYINT NOT NULL DEFAULT 0;
ALTER TABLE upload_sessions ADD COLUMN compression TINYINT NOT NULL DEFAULT 0;

-- The size of a transfer before compression (bytes is what was sent);
-- NULL for transfers from before compression.
ALTER TABLE transfers ADD COLUMN plain_bytes BIGINT NULL;

-- The current files' size before compression and as stored, for the dashboard.
ALTER TABLE metrics_minute
  ADD COLUMN files_plain_bytes BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN files_stored_bytes BIGINT NOT NULL DEFAULT 0;
