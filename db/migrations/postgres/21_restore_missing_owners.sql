-- +migrate Up
-- Files an interrupted upload left without an owner: give each back to the
-- uploader named in its own record, so it shows in their list and they can
-- remove it. Their usage is not charged for it. A file on the removed list, or
-- one whose record names no uploader, is left as it is (and is not served).
INSERT INTO blob_references (pubkey, hash, created)
SELECT b.pubkey, b.hash, b.created
FROM blobs b
WHERE b.pubkey <> ''
  AND NOT EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = b.hash)
  AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = b.hash)
-- An upload finishing at this moment may add the same owner.
ON CONFLICT (pubkey, hash) DO NOTHING;

-- +migrate Down
-- Nothing to undo: which references were restored is not recorded.
SELECT 1;
