CREATE TABLE users (
  id                 BIGINT AUTO_INCREMENT PRIMARY KEY,
  username           VARCHAR(64)  NOT NULL UNIQUE,
  role               VARCHAR(16)  NOT NULL DEFAULT 'user',   -- admin | user
  password_hash      VARCHAR(100) NULL,                      -- web UI login (admins)
  disabled           BOOLEAN      NOT NULL DEFAULT FALSE,
  read_only          BOOLEAN      NOT NULL DEFAULT FALSE,
  quota_bytes        BIGINT       NOT NULL DEFAULT 0,        -- 0 = unlimited
  key_salt           VARBINARY(64)  NULL,
  wrapped_master_key VARBINARY(256) NULL,
  public_key         VARBINARY(256) NULL,                    -- reserved for sharing
  created_at         DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
);

CREATE TABLE tokens (
  id          BIGINT AUTO_INCREMENT PRIMARY KEY,
  user_id     BIGINT      NOT NULL,
  name        VARCHAR(100) NOT NULL,
  token_hash  BINARY(32)  NOT NULL UNIQUE,
  prefix      VARCHAR(12) NOT NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  last_used   DATETIME(3) NULL,
  revoked     BOOLEAN     NOT NULL DEFAULT FALSE,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE devices (
  id          BIGINT AUTO_INCREMENT PRIMARY KEY,
  user_id     BIGINT       NOT NULL,
  name        VARCHAR(100) NOT NULL,
  os          VARCHAR(32)  NOT NULL,
  created_at  DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  last_seen   DATETIME(3)  NULL,
  last_ip     VARCHAR(64)  NULL,
  latency_ms  DOUBLE       NULL,
  revoked     BOOLEAN      NOT NULL DEFAULT FALSE,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE sessions (
  token_hash  BINARY(32)  PRIMARY KEY,
  user_id     BIGINT      NOT NULL,
  device_id   BIGINT      NULL,          -- NULL for admin web sessions
  csrf        VARCHAR(64) NOT NULL DEFAULT '',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  expires_at  DATETIME(3) NOT NULL,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
  FOREIGN KEY (device_id) REFERENCES devices(id) ON DELETE CASCADE
);

CREATE TABLE volumes (
  id             BIGINT AUTO_INCREMENT PRIMARY KEY,
  name           VARCHAR(64)  NOT NULL UNIQUE,
  path           VARCHAR(512) NOT NULL,
  capacity_bytes BIGINT       NOT NULL DEFAULT 0,   -- 0 = limited by disk only
  status         VARCHAR(16)  NOT NULL DEFAULT 'active', -- active | readonly | disabled
  created_at     DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
);

CREATE TABLE blobs (
  id            CHAR(32)    PRIMARY KEY,
  volume_id     BIGINT      NOT NULL,
  size          BIGINT      NOT NULL,
  cipher_sha256 CHAR(64)    NOT NULL,
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  deleted_at    DATETIME(3) NULL,     -- set when no file references it; GC removes later
  FOREIGN KEY (volume_id) REFERENCES volumes(id),
  INDEX (deleted_at)
);

CREATE TABLE spaces (
  id            BIGINT AUTO_INCREMENT PRIMARY KEY,
  owner_user_id BIGINT       NOT NULL,
  name          VARCHAR(100) NOT NULL,
  kind          VARCHAR(16)  NOT NULL DEFAULT 'personal', -- personal | shared
  change_seq    BIGINT       NOT NULL DEFAULT 0,
  created_at    DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  FOREIGN KEY (owner_user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE space_members (
  space_id          BIGINT      NOT NULL,
  user_id           BIGINT      NOT NULL,
  role              VARCHAR(16) NOT NULL DEFAULT 'owner', -- owner | editor | viewer
  wrapped_space_key VARBINARY(256) NULL,
  PRIMARY KEY (space_id, user_id),
  FOREIGN KEY (space_id) REFERENCES spaces(id) ON DELETE CASCADE,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE files (
  id            BIGINT AUTO_INCREMENT PRIMARY KEY,
  space_id      BIGINT        NOT NULL,
  path          VARCHAR(1024) NOT NULL,
  path_hash     BINARY(32)    NOT NULL,
  is_dir        BOOLEAN       NOT NULL DEFAULT FALSE,
  size          BIGINT        NOT NULL DEFAULT 0,
  cipher_size   BIGINT        NOT NULL DEFAULT 0,
  mtime_ms      BIGINT        NOT NULL DEFAULT 0,
  blob_id       CHAR(32)      NULL,
  content_mac   CHAR(64)      NOT NULL DEFAULT '',
  cipher_sha256 CHAR(64)      NOT NULL DEFAULT '',
  version       BIGINT        NOT NULL DEFAULT 1,
  deleted       BOOLEAN       NOT NULL DEFAULT FALSE,
  seq           BIGINT        NOT NULL,
  modified_by_user   BIGINT   NULL,
  modified_by_device BIGINT   NULL,
  updated_at    DATETIME(3)   NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  UNIQUE KEY (space_id, path_hash),
  INDEX (space_id, seq),
  INDEX (space_id, path(255)),
  INDEX (blob_id),
  FOREIGN KEY (space_id) REFERENCES spaces(id) ON DELETE CASCADE
);

CREATE TABLE transfers (
  id          BIGINT AUTO_INCREMENT PRIMARY KEY,
  ts          DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  user_id     BIGINT       NOT NULL,
  device_id   BIGINT       NULL,
  direction   VARCHAR(8)   NOT NULL, -- up | down
  path        VARCHAR(1024) NOT NULL,
  bytes       BIGINT       NOT NULL,
  duration_ms BIGINT       NOT NULL,
  ok          BOOLEAN      NOT NULL,
  error       VARCHAR(255) NOT NULL DEFAULT '',
  INDEX (ts),
  INDEX (user_id, ts)
);

CREATE TABLE metrics_minute (
  ts             DATETIME    PRIMARY KEY,
  bytes_in       BIGINT      NOT NULL DEFAULT 0,
  bytes_out      BIGINT      NOT NULL DEFAULT 0,
  requests       BIGINT      NOT NULL DEFAULT 0,
  uploads        INT         NOT NULL DEFAULT 0,
  downloads      INT         NOT NULL DEFAULT 0,
  avg_latency_ms DOUBLE      NULL,
  files_total    BIGINT      NOT NULL DEFAULT 0,
  stored_bytes   BIGINT      NOT NULL DEFAULT 0
);
