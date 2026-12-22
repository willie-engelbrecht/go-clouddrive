-- One-time codes that connect a phone: a signed-in device makes one (shown
-- as a QR code) and the phone signs in with it instead of a token.
CREATE TABLE pairing_codes (
  code_hash   BINARY(32)  PRIMARY KEY,
  user_id     BIGINT      NOT NULL,
  expires_at  DATETIME(3) NOT NULL,
  used        BOOLEAN     NOT NULL DEFAULT FALSE,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
