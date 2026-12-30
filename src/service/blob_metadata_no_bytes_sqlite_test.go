package service

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// Every file's bytes are also in the blobs table, so a lookup that selects
// the whole row drags the content out of the database: up to the largest
// file per call, holding a pooled connection while it does. Lookups that
// need only the record must not select the content column.

// recordingDB records the SQL of every query it runs.
type recordingDB struct {
	db.DBTX
	mu      sync.Mutex
	queries []string
}

func (r *recordingDB) record(q string) {
	r.mu.Lock()
	r.queries = append(r.queries, q)
	r.mu.Unlock()
}

func (r *recordingDB) QueryContext(ctx context.Context, q string, args ...interface{}) (*sql.Rows, error) {
	r.record(q)
	return r.DBTX.QueryContext(ctx, q, args...)
}

func (r *recordingDB) QueryRowContext(ctx context.Context, q string, args ...interface{}) *sql.Row {
	r.record(q)
	return r.DBTX.QueryRowContext(ctx, q, args...)
}

func (r *recordingDB) reset() {
	r.mu.Lock()
	r.queries = nil
	r.mu.Unlock()
}

var (
	contentColumn = regexp.MustCompile(`(^|[\s,.])blob([\s,]|$)`)
	selectList    = regexp.MustCompile(`(?is)\bselect\b(.*?)\bfrom\b`)
)

// requireNoContentRead fails if any recorded SELECT reads the content column,
// directly or through *.
func (r *recordingDB) requireNoContentRead(t *testing.T, what string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.queries, "%s ran no query through the recorder", what)
	for _, q := range r.queries {
		// sqlc prefixes each query with a "-- name: ..." comment, and names
		// like GetBlobFromHash contain the word "from".
		var lines []string
		for _, line := range strings.Split(q, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				lines = append(lines, line)
			}
		}
		m := selectList.FindStringSubmatch(strings.Join(lines, "\n"))
		if m == nil {
			continue
		}
		cols := m[1]
		assert.NotContains(t, cols, "*", "%s selects every column:\n%s", what, q)
		assert.False(t, contentColumn.MatchString(cols), "%s selects the content column:\n%s", what, q)
	}
}

func TestMetadataLookupsDoNotReadContent(t *testing.T) {
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/meta.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	rec := &recordingDB{DBTX: database}
	blobs, err := NewBlobService(database, db.New(rec), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	ctx := context.Background()
	_, _, err = blobs.SaveWithDedup(ctx, rmAlice, rmHash, "", int64(len(rmData)), "text/plain", rmData, 1, core.EncryptionModeNone)
	require.NoError(t, err)

	rec.reset()
	exists, err := blobs.Exists(ctx, rmHash)
	require.NoError(t, err)
	require.True(t, exists)
	rec.requireNoContentRead(t, "Exists")

	rec.reset()
	desc, err := blobs.GetDescriptor(ctx, rmHash)
	require.NoError(t, err)
	assert.Equal(t, int64(len(rmData)), desc.Size)
	rec.requireNoContentRead(t, "GetDescriptor")

	rec.reset()
	listed, err := blobs.GetFromPubkey(ctx, rmAlice)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, rmHash, listed[0].Sha256)
	assert.Equal(t, int64(len(rmData)), listed[0].Size)
	rec.requireNoContentRead(t, "GetFromPubkey (list)")

	rec.reset()
	_, newRef, err := blobs.SaveWithDedup(ctx, rmBob, rmHash, "", int64(len(rmData)), "text/plain", rmData, 2, core.EncryptionModeNone)
	require.NoError(t, err)
	assert.True(t, newRef)
	rec.requireNoContentRead(t, "the dedup check in SaveWithDedup")

	// The full read still returns the content.
	full, err := blobs.GetFromHash(ctx, rmHash)
	require.NoError(t, err)
	assert.Equal(t, rmData, full.Blob)
}
