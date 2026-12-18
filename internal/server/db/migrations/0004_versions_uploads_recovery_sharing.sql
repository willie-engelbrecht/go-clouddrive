-- Earlier contents of files (version history) and deleted files (trash).
-- A row is written when a file's content is replaced or deleted; it keeps
-- the blob alive until the row expires (VERSION_RETENTION_DAYS).
CREATE TABLE file_versions (
  id                 BIGINT AUTO_INCREMENT PRIMARY KEY,
  space_id           BIGINT        NOT NULL,
  path               VARCHAR(1024) NOT NULL,
  path_hash          BINARY(32)    NOT NULL,
  version            BIGINT        NOT NULL, -- the file version this content was
  size               BIGINT        NOT NULL,
  cipher_size        BIGINT        NOT NULL,
  mtime_ms           BIGINT        NOT NULL,
  blob_id            CHAR(32)      NOT NULL,
  content_mac        CHAR(64)      NOT NULL,
  cipher_sha256      CHAR(64)      NOT NULL,
  key_version        BIGINT        NOT NULL DEFAULT 1,
  deleted            BOOLEAN       NOT NULL DEFAULT FALSE, -- replaced by a delete: in the trash
  modified_by_user   BIGINT        NULL, -- who wrote this content
  modified_by_device BIGINT        NULL,
  replaced_at        DATETIME(3)   NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  INDEX (space_id, path_hash, id),
  INDEX (space_id, deleted, replaced_at),
  INDEX (replaced_at),
  INDEX (blob_id),
  FOREIGN KEY (space_id) REFERENCES spaces(id) ON DELETE CASCADE
);

-- Resumable uploads: the encrypted data arrives in chunks into a partial
-- file on a volume; the row says what to commit when it is complete.
CREATE TABLE upload_sessions (
  id            CHAR(32)      PRIMARY KEY,
  user_id       BIGINT        NOT NULL,
  device_id     BIGINT        NULL,
  space_id      BIGINT        NOT NULL,
  volume_id     BIGINT        NOT NULL,
  path          VARCHAR(1024) NOT NULL,
  base_version  BIGINT        NOT NULL,
  size          BIGINT        NOT NULL,
  cipher_size   BIGINT        NOT NULL,
  mtime_ms      BIGINT        NOT NULL,
  content_mac   CHAR(64)      NOT NULL,
  cipher_sha256 CHAR(64)      NOT NULL,
  key_version   BIGINT        NOT NULL,
  reencrypt     BOOLEAN       NOT NULL DEFAULT FALSE,
  created_at    DATETIME(3)   NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  INDEX (created_at),
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
  FOREIGN KEY (space_id) REFERENCES spaces(id) ON DELETE CASCADE
);

-- Recovery key: a second wrap of the master key, by a key the user stores
-- offline. Key pair: lets other users share a space with this user (the
-- private key is wrapped by the master key; public_key exists since 0001).
ALTER TABLE users
  ADD COLUMN recovery_salt               VARBINARY(32)  NULL,
  ADD COLUMN recovery_wrapped_master_key VARBINARY(256) NULL,
  ADD COLUMN wrapped_private_key         VARBINARY(256) NULL;

-- A space key sealed to the member's public key (shared with them), rather
-- than wrapped by their master key.
ALTER TABLE space_keys ADD COLUMN sealed BOOLEAN NOT NULL DEFAULT FALSE;
