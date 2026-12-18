-- Encryption key versions: a space's key can be replaced by a new one
-- (re-encryption). Every file records which version encrypted it, and each
-- member keeps every version that live files still use.
ALTER TABLE users
  ADD COLUMN key_epoch BIGINT NOT NULL DEFAULT 1,                  -- bumped when the passphrase or keys change
  ADD COLUMN key_change_requested VARCHAR(16) NOT NULL DEFAULT ''; -- '' | passphrase | reencrypt (set by an admin)

ALTER TABLE spaces ADD COLUMN key_version BIGINT NOT NULL DEFAULT 1; -- version new uploads use
ALTER TABLE files ADD COLUMN key_version BIGINT NOT NULL DEFAULT 1;

CREATE TABLE space_keys (
  space_id    BIGINT         NOT NULL,
  user_id     BIGINT         NOT NULL,
  version     BIGINT         NOT NULL,
  wrapped_key VARBINARY(256) NOT NULL, -- the space key wrapped by the member's master key
  PRIMARY KEY (space_id, user_id, version),
  FOREIGN KEY (space_id) REFERENCES spaces(id) ON DELETE CASCADE,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

INSERT INTO space_keys (space_id, user_id, version, wrapped_key)
  SELECT space_id, user_id, 1, wrapped_space_key FROM space_members WHERE wrapped_space_key IS NOT NULL;
