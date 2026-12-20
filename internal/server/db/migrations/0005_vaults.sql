-- Vaults: shared spaces whose key is also locked by a password of their own.
ALTER TABLE spaces ADD COLUMN vault BOOLEAN NOT NULL DEFAULT FALSE;

-- A copy of a vault's key for the member's recovery key: the public key it
-- is sealed to, then the sealed key.
ALTER TABLE space_members ADD COLUMN vault_recovery VARBINARY(256) NULL;

-- Public key of the pair derived from the recovery key.
ALTER TABLE users ADD COLUMN recovery_public_key VARBINARY(32) NULL;
