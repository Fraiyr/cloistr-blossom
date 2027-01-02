-- +migrate Up
-- When a person recorded that the storage hold for a preserved report is set.
ALTER TABLE reports ADD COLUMN hold_set_at INTEGER;
ALTER TABLE reports ADD COLUMN hold_set_by TEXT;

-- +migrate Down
ALTER TABLE reports DROP COLUMN hold_set_by;
ALTER TABLE reports DROP COLUMN hold_set_at;
