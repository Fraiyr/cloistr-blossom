-- +migrate Up
-- Files whose bytes still have to be removed from object storage. Written in
-- the transaction that removes the file's record and taken off once the bytes
-- are gone, so a store that is down or a server that stops in between cannot
-- leave them behind for good.
CREATE TABLE IF NOT EXISTS object_removals (
    hash       TEXT PRIMARY KEY,
    since      INTEGER NOT NULL,            -- unix seconds, when it was first due
    token      INTEGER NOT NULL,            -- tells this removal from a later one
    attempts   INTEGER NOT NULL DEFAULT 0,
    last_error TEXT
);

-- +migrate Down
DROP TABLE IF EXISTS object_removals;
