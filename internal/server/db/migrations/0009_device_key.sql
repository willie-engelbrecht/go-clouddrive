-- A device is known again when it signs in once more (after signing out or
-- reinstalling): the client sends a hash of a stable ID of the device.
ALTER TABLE devices ADD COLUMN device_key VARCHAR(64) NULL;
CREATE INDEX devices_user_key ON devices (user_id, device_key);
