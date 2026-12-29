-- Whether the cloud backup includes the files of the user's spaces: their
-- personal space, and the shared folders and vaults they own.
ALTER TABLE users ADD COLUMN s3_backup BOOLEAN NOT NULL DEFAULT TRUE;
