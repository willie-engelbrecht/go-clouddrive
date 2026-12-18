ALTER TABLE devices ADD COLUMN client_version VARCHAR(32) NOT NULL DEFAULT '';

CREATE TABLE device_metrics_minute (
  ts             DATETIME    NOT NULL,
  device_id      BIGINT      NOT NULL,
  bytes_in       BIGINT      NOT NULL DEFAULT 0,
  bytes_out      BIGINT      NOT NULL DEFAULT 0,
  uploads        INT         NOT NULL DEFAULT 0,
  downloads      INT         NOT NULL DEFAULT 0,
  avg_latency_ms DOUBLE      NULL,
  files_total    BIGINT      NOT NULL DEFAULT 0,
  PRIMARY KEY (device_id, ts)
);
