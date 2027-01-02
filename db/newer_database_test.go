package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Going back to an older version must work: its migrations folder does not
// know what a newer one has already done to the database.
func TestStartsOnADatabaseOfANewerVersion(t *testing.T) {
	path := t.TempDir() + "/newer.sqlite3"
	first, err := NewDB(path, "migrations")
	require.NoError(t, err)
	_, err = first.Exec(`INSERT INTO gorp_migrations (id, applied_at) VALUES ('99_from_the_future.sql', CURRENT_TIMESTAMP)`)
	require.NoError(t, err)
	require.NoError(t, first.Close())
	again, err := NewDB(path, "migrations")
	require.NoError(t, err)
	require.NoError(t, again.Close())
}
