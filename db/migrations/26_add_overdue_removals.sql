-- +migrate Up
-- A removal carried out although a report is undecided, because the operator has
-- set a limit in days. The retry must know, or it would hold back again.
ALTER TABLE object_removals ADD COLUMN overdue BOOLEAN NOT NULL DEFAULT FALSE;

-- +migrate Down
ALTER TABLE object_removals DROP COLUMN overdue;
