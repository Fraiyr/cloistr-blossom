package gin

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A csam report is evidence: acting on it hides the file from everyone and
// deletes nothing. These tests drive the whole server.

type preserveEnv struct {
	t     *testing.T
	r     http.Handler
	db    *sql.DB
	token string
	store string // the object store's folder
	alice string // secret keys
	bob   string
	data  []byte
	hash  string
	paths [][2]string // every registered /:hash route
}

func newPreserveEnv(t *testing.T) *preserveEnv {
	t.Helper()
	return newPreserveEnvLogging(t, nil)
}

func newPreserveEnvLogging(t *testing.T, log *zap.Logger) *preserveEnv {
	t.Helper()
	env := newAdminEnv(t)
	env.log = log
	engine, database := env.server()
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 400, 400))))
	sum := sha256.Sum256(picture.Bytes())
	e := &preserveEnv{
		t: t, r: engine, db: database, token: env.login(engine), store: env.store,
		alice: nostr.GeneratePrivateKey(), bob: nostr.GeneratePrivateKey(),
		data: picture.Bytes(), hash: hex.EncodeToString(sum[:]),
	}
	for _, rt := range engine.Routes() {
		if strings.HasPrefix(rt.Path, "/:hash") {
			e.paths = append(e.paths, [2]string{rt.Method, rt.Path})
		}
	}
	require.Greater(t, len(e.paths), 15)
	for _, sk := range []string{e.alice, e.bob} {
		w := e.as(sk, "upload", http.MethodPut, "/upload", e.data)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	return e
}

// authFor is the Authorization header of sk for action on hash.
func (e *preserveEnv) authFor(sk, action, hash string) string {
	e.t.Helper()
	ev := nostr.Event{Kind: 24242, CreatedAt: nostr.Now(), Content: action, Tags: nostr.Tags{
		{"t", action}, {"x", hash}, {"expiration", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)},
	}}
	require.NoError(e.t, ev.Sign(sk))
	raw, err := json.Marshal(ev)
	require.NoError(e.t, err)
	return "Nostr " + base64.StdEncoding.EncodeToString(raw)
}

// as sends a request signed by sk for this file.
func (e *preserveEnv) as(sk, action, method, path string, body []byte) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", e.authFor(sk, action, e.hash))
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func (e *preserveEnv) call(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(e.t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/admin") {
		withBearer(req, e.token)
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

var reportSenders int

func (e *preserveEnv) report(hash, reason string) int {
	e.t.Helper()
	// Each report from a sender of its own: one address may have only one
	// open unsigned report per file.
	reportSenders++
	raw, err := json.Marshal(map[string]string{"blob_hash": hash, "reason": reason})
	require.NoError(e.t, err)
	req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4000", reportSenders%250+1)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	require.Equal(e.t, http.StatusCreated, w.Code, w.Body.String())
	var resp ReportResponse
	require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &resp))
	return int(resp.ID)
}

func (e *preserveEnv) act(id int, action string, ban ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.actSeeing(id, e.getReport(id).Reason, action, ban...)
}

// actSeeing decides on a report as shown with the category seen.
func (e *preserveEnv) actSeeing(id int, seen, action string, ban ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call(http.MethodPost, fmt.Sprintf("/admin/api/reports/%d/action", id), map[string]any{"action": action, "ban": ban, "reason": seen})
}

func (e *preserveEnv) pubkey(sk string) string {
	e.t.Helper()
	pk, err := nostr.GetPublicKey(sk)
	require.NoError(e.t, err)
	return pk
}

func (e *preserveEnv) blocked() (n int) {
	e.t.Helper()
	require.NoError(e.t, e.db.QueryRow(`SELECT COUNT(*) FROM blocklist`).Scan(&n))
	return n
}

func (e *preserveEnv) getReport(id int) (r AdminReport) {
	e.t.Helper()
	w := e.call(http.MethodGet, fmt.Sprintf("/admin/api/reports/%d", id), nil)
	require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &r))
	return r
}

// evidence is everything stored about the file: record, bytes, owners, times.
func (e *preserveEnv) evidence() string {
	e.t.Helper()
	var row, refs sql.NullString
	require.NoError(e.t, e.db.QueryRow(`SELECT group_concat(pubkey || hash || type || size || hex(blob) || created || encryption_mode || ref_count) FROM blobs`).Scan(&row))
	require.NoError(e.t, e.db.QueryRow(`SELECT group_concat(k) FROM (SELECT pubkey || hash || created || coalesce(deleted_at, '') AS k FROM blob_references ORDER BY k)`).Scan(&refs))
	return row.String + "|" + refs.String
}

func (e *preserveEnv) requireHiddenEverywhere() {
	e.t.Helper()
	for _, rt := range e.paths {
		path := strings.NewReplacer(":hash", e.hash, ":quality", "720p", ":segment", "seg0.ts", ":lang", "en").Replace(rt[1])
		for _, p := range []string{path, strings.Replace(path, e.hash, strings.ToUpper(e.hash), 1)} {
			action := "upload"
			if rt[0] == http.MethodDelete {
				action = "delete"
			}
			w := e.as(e.alice, action, rt[0], p, []byte("{}"))
			assert.Equal(e.t, http.StatusNotFound, w.Code, "%s %s: %s", rt[0], rt[1], w.Body)
			assert.NotContains(e.t, strings.ToLower(w.Body.String()), "preserv", "%s %s", rt[0], rt[1])
			assert.NotContains(e.t, strings.ToLower(w.Body.String()), "csam", "%s %s", rt[0], rt[1])
		}
	}
	for _, p := range []string{"/" + e.hash + ".png", "/" + e.hash + "?thumbnail=small", "/" + e.hash + "/thumb?w=150&h=150"} {
		assert.Equal(e.t, http.StatusNotFound, e.call(http.MethodGet, p, nil).Code, p)
	}
	req := httptest.NewRequest(http.MethodGet, "/"+e.hash, nil)
	req.Header.Set("Range", "bytes=0-3")
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	assert.Equal(e.t, http.StatusNotFound, w.Code, "range")

	pk, err := nostr.GetPublicKey(e.alice)
	require.NoError(e.t, err)
	for _, p := range []string{"/list/" + pk, "/list/" + pk + "?limit=10"} {
		w = e.as(e.alice, "list", http.MethodGet, p, nil)
		require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
		assert.NotContains(e.t, w.Body.String(), e.hash, "the owner's own list")
	}
	w = e.call(http.MethodPost, "/batch/status", map[string][]string{"hashes": {e.hash}})
	require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(e.t, w.Body.String(), `"exists":false`)
	w = e.call(http.MethodPost, "/batch/download", map[string]any{"hashes": []string{e.hash}, "format": "tar"})
	assert.NotContains(e.t, w.Body.String(), string(e.data), "archive download")

	w = e.as(e.alice, "upload", http.MethodPut, "/upload", e.data)
	assert.GreaterOrEqual(e.t, w.Code, 400, "it cannot come back")
	assert.NotContains(e.t, w.Body.String(), "csam")
	assert.NotContains(e.t, w.Body.String(), "preserv")
	assert.Equal(e.t, http.StatusForbidden, e.as(e.alice, "media", http.MethodPut, "/media", e.data).Code, "nor processed")
}

func TestPreserve_ActingOnEvidenceHidesAndDeletesNothing(t *testing.T) {
	for _, action := range []string{"removed", "user_banned"} {
		t.Run(action, func(t *testing.T) {
			e := newPreserveEnv(t)
			// Fill the caches a hidden file could otherwise be served from.
			require.Equal(t, http.StatusOK, e.call(http.MethodGet, "/"+e.hash+"?thumbnail=small", nil).Code)
			require.Equal(t, http.StatusOK, e.call(http.MethodGet, "/"+e.hash+"/thumb?w=150&h=150", nil).Code)
			before := e.evidence()

			id := e.report(e.hash, "csam")
			var ban []string
			if action == "user_banned" {
				ban = []string{e.pubkey(e.alice)}
			}
			w := e.act(id, action, ban...)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			require.Equal(t, before, e.evidence(), "record, bytes, owners and times must be untouched")
			require.Equal(t, "preserved", e.getReport(id).Status)
			e.requireHiddenEverywhere()
			require.Equal(t, before, e.evidence(), "nothing a user does may touch it either")

			require.Equal(t, len(ban), e.blocked())

			// Pressing it again is harmless; nothing else can move the report.
			require.Equal(t, http.StatusOK, e.act(id, action, ban...).Code)
			require.Equal(t, http.StatusConflict, e.act(id, "dismissed").Code)
			require.Equal(t, "preserved", e.getReport(id).Status)
			require.Equal(t, before, e.evidence())
		})
	}
}

// Reports may name the hash in uppercase; files are stored in lowercase.
func TestPreserve_UppercaseHashInReport(t *testing.T) {
	e := newPreserveEnv(t)
	before := e.evidence()
	id := e.report(strings.ToUpper(e.hash), "csam")
	require.Equal(t, http.StatusOK, e.act(id, "removed").Code)
	require.Equal(t, before, e.evidence())
	require.Equal(t, http.StatusNotFound, e.call(http.MethodGet, "/"+e.hash, nil).Code)
}

// Removing the file over some other report about it would destroy it too, and
// a later removal must not end the preservation.
func TestPreserve_OtherReportsOnTheSameFileCannotDeleteIt(t *testing.T) {
	e := newPreserveEnv(t)
	before := e.evidence()
	evidence, copyright := e.report(e.hash, "csam"), e.report(e.hash, "copyright")
	require.Equal(t, http.StatusOK, e.act(copyright, "removed").Code)
	require.Equal(t, before, e.evidence(), "an open csam report protects the file")
	require.Equal(t, http.StatusOK, e.act(evidence, "removed").Code)
	later := e.report(e.hash, "abuse")
	require.Equal(t, http.StatusOK, e.act(later, "user_banned", e.pubkey(e.bob)).Code)
	require.Equal(t, before, e.evidence())
	var reason string
	require.NoError(t, e.db.QueryRow(`SELECT reason FROM removed_blobs`).Scan(&reason))
	require.Equal(t, "csam", reason)
}

func TestPreserve_ReportCanBeMovedToCSAMBeforeActing(t *testing.T) {
	e := newPreserveEnv(t)
	before := e.evidence()
	id := e.report(e.hash, "other")
	path := fmt.Sprintf("/admin/api/reports/%d", id)

	require.Equal(t, http.StatusBadRequest, e.call(http.MethodPatch, path, map[string]string{"reason": "copyright"}).Code)
	require.Equal(t, http.StatusOK, e.call(http.MethodPatch, path, map[string]string{"reason": "csam"}).Code)
	got := e.getReport(id)
	require.Equal(t, "csam", got.Reason)
	require.Empty(t, got.BlobURL, "no address, so nothing can show a preview")

	require.Equal(t, http.StatusOK, e.act(id, "removed").Code)
	require.Equal(t, before, e.evidence())
	require.Equal(t, http.StatusConflict, e.call(http.MethodPatch, path, map[string]string{"reason": "csam"}).Code)
	require.Equal(t, http.StatusNotFound, e.call(http.MethodPatch, "/admin/api/reports/999", map[string]string{"reason": "csam"}).Code)
}

func TestPreserve_AdminDeleteIsRefused(t *testing.T) {
	e := newPreserveEnv(t)
	before := e.evidence()
	id := e.report(e.hash, "csam")
	refused := func(when string) {
		for _, q := range []string{"", "?confirm=true"} {
			w := e.call(http.MethodDelete, "/admin/api/blobs/"+e.hash+q, nil)
			require.Equal(t, http.StatusConflict, w.Code, "%s: %s", when, w.Body)
		}
		require.Equal(t, before, e.evidence(), when)
	}
	refused("while the report waits")
	require.Equal(t, http.StatusOK, e.act(id, "removed").Code)
	refused("once preserved")
}

// While the report waits, an owner's delete looks like any other.
func TestPreserve_OwnersDeleteWaitsForTheReport(t *testing.T) {
	e := newPreserveEnv(t)
	id := e.report(e.hash, "csam")
	list := func(sk string) string {
		w := e.as(sk, "list", http.MethodGet, "/list/"+e.pubkey(sk), nil)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	for _, sk := range []string{e.alice, e.bob} {
		require.Contains(t, list(sk), e.hash)
		require.Equal(t, http.StatusOK, e.as(sk, "delete", http.MethodDelete, "/"+e.hash, nil).Code)
		require.NotContains(t, list(sk), e.hash)
	}
	require.Equal(t, http.StatusNotFound, e.call(http.MethodGet, "/"+e.hash, nil).Code)
	require.Equal(t, http.StatusNotFound, e.as(e.alice, "delete", http.MethodDelete, "/"+e.hash, nil).Code)
	held := e.evidence()
	require.Contains(t, held, e.pubkey(e.alice))
	require.Contains(t, held, e.pubkey(e.bob))

	w := e.act(id, "user_banned", e.pubkey(e.alice), e.pubkey(e.bob))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"file_gone":false`)
	require.Equal(t, 2, e.blocked())
	require.Equal(t, held, e.evidence())
}

func TestBan_NamesTheKeysAndSaysWhatHappened(t *testing.T) {
	e := newPreserveEnv(t)
	before := e.evidence()
	id := e.report(e.hash, "csam")
	w := e.call(http.MethodGet, fmt.Sprintf("/admin/api/reports/%d/owners", id), nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), e.pubkey(e.alice))
	require.Contains(t, w.Body.String(), e.pubkey(e.bob))

	require.Equal(t, http.StatusBadRequest, e.act(id, "user_banned").Code, "whom?")
	stranger := e.pubkey(nostr.GeneratePrivateKey())
	require.Equal(t, http.StatusBadRequest, e.act(id, "user_banned", e.pubkey(e.alice), stranger).Code)
	require.Zero(t, e.blocked())
	require.Equal(t, "pending", e.getReport(id).Status, "a refused ban changes nothing")
	require.Equal(t, before, e.evidence())

	// An ordinary report bans both owners too, although the file goes.
	other := newPreserveEnv(t)
	oid := other.report(other.hash, "illegal")
	w = other.act(oid, "user_banned", other.pubkey(other.alice), other.pubkey(other.bob))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "The file was deleted. 2 keys were banned.")
	require.Equal(t, 2, other.blocked())

	// Nothing left, nobody known: say so.
	gone := e.report(strings.Repeat("ab", 32), "csam")
	w = e.act(gone, "user_banned")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "Nobody was banned")
	require.Contains(t, w.Body.String(), "Ask for a storage hold today")
	require.Equal(t, "preserved", e.getReport(gone).Status)
	hold := fmt.Sprintf("/admin/api/reports/%d/hold", gone)
	require.Equal(t, http.StatusConflict, e.call(http.MethodPost, fmt.Sprintf("/admin/api/reports/%d/hold", id), nil).Code, "not preserved")
	require.Zero(t, e.getReport(gone).HoldSetAt)
	require.Equal(t, http.StatusOK, e.call(http.MethodPost, hold, nil).Code)
	require.NotZero(t, e.getReport(gone).HoldSetAt)
}

// Unknown is not "allowed".
func TestPreserve_UnreadableRemovedListServesNothing(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusOK, e.call(http.MethodGet, "/"+e.hash+"?thumbnail=small", nil).Code)
	_, err := e.db.Exec(`ALTER TABLE removed_blobs RENAME TO unreadable`)
	require.NoError(t, err)
	for _, rt := range e.paths {
		if rt[0] != http.MethodGet && rt[0] != http.MethodHead {
			continue
		}
		path := strings.NewReplacer(":hash", e.hash, ":quality", "720p", ":segment", "seg0.ts", ":lang", "en").Replace(rt[1])
		assert.Equal(t, http.StatusServiceUnavailable, e.call(rt[0], path, nil).Code, "%s %s", rt[0], rt[1])
	}
	assert.Equal(t, http.StatusServiceUnavailable, e.call(http.MethodGet, "/"+e.hash+"?thumbnail=small", nil).Code, "cached variant")
}

func TestPreserve_AlertCountsAndNamesNothing(t *testing.T) {
	e := newPreserveEnv(t)
	id := e.report(e.hash, "csam")
	body := insideGet("/metrics", nil).Body.String()
	require.Contains(t, body, "blossom_csam_reports_pending 1\n")
	require.NotContains(t, body, "report_id")
	require.Regexp(t, `blossom_csam_reports_refreshed_timestamp_seconds [1-9]`, body)
	require.NotContains(t, body, e.hash)
	require.Equal(t, http.StatusOK, e.act(id, "removed").Code)
	body = insideGet("/metrics", nil).Body.String()
	require.Contains(t, body, "blossom_reports_preserved_last_day{file=\"kept\"} 1\n")
	require.Contains(t, body, "blossom_csam_reports_pending 0\n")
	require.NotContains(t, body, "report_id")
	require.NotContains(t, body, e.hash)
}

func TestPreserve_DashboardWording(t *testing.T) {
	e := newPreserveEnv(t)
	page := e.call(http.MethodGet, "/admin/", nil).Body.String()
	require.Contains(t, page, "Hide and preserve")
	require.Contains(t, page, "Change to csam")
	require.Contains(t, page, "Storage hold is set")
	require.NotContains(t, page, "<img")
	require.NotContains(t, page, "blob_url")
}

// Any other category still deletes.
func TestRemove_OrdinaryReportStillDeletes(t *testing.T) {
	e := newPreserveEnv(t)
	id := e.report(e.hash, "copyright")
	require.Equal(t, http.StatusOK, e.act(id, "removed").Code)
	var n int
	require.NoError(t, e.db.QueryRow(`SELECT COUNT(*) FROM blobs`).Scan(&n))
	require.Zero(t, n)
	require.Equal(t, "actioned", e.getReport(id).Status)
}

// A deleted file must not live on in what was made from it.
func TestDelete_CachedCopiesAreNotServedAfterwards(t *testing.T) {
	e := newPreserveEnv(t)
	paths := []string{"/" + e.hash + "?thumbnail=small", "/" + e.hash + "/thumb?w=150&h=150"}
	for _, p := range paths {
		require.Equal(t, http.StatusOK, e.call(http.MethodGet, p, nil).Code, p)
	}
	for _, sk := range []string{e.alice, e.bob} {
		require.Equal(t, http.StatusOK, e.as(sk, "delete", http.MethodDelete, "/"+e.hash, nil).Code)
	}
	for _, p := range paths {
		require.Equal(t, http.StatusNotFound, e.call(http.MethodGet, p, nil).Code, p)
	}
}

// The original of PUT /media is not stored; the link to it is.
func TestMedia_NotesWhatTheCopyWasMadeFrom(t *testing.T) {
	e := newPreserveEnv(t)
	w := e.as(e.alice, "media", http.MethodPut, "/media", e.data)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var original, processed string
	require.NoError(t, e.db.QueryRow(`SELECT original_hash, processed_hash FROM media_derivations`).Scan(&original, &processed))
	require.Equal(t, e.hash, original)
	require.Contains(t, w.Body.String(), processed)
	require.NotEqual(t, original, processed)

	_, err := e.db.Exec(`DROP TABLE media_derivations`)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, e.as(e.alice, "media", http.MethodPut, "/media", e.data).Code)
}

// What a client sees when the bucket is not the one the records belong to.
func TestWrongBucket_LooksLikeAnOutageNotLikeADelete(t *testing.T) {
	e := newPreserveEnv(t)
	// The local store of the test server is a temporary folder: empty it.
	_, err := e.db.Exec(`UPDATE blobs SET blob = $1`, []byte{})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, e.call(http.MethodGet, "/"+e.hash, nil).Code, "read from the object store")
	emptyDir(t, e.store)

	for _, p := range []string{"/" + e.hash, "/" + e.hash + "?thumbnail=small", "/" + e.hash + "/thumb"} {
		w := e.call(http.MethodGet, p, nil)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, p)
		require.NotEmpty(t, w.Header().Get("Retry-After"), p)
	}
	require.Equal(t, http.StatusOK, e.call(http.MethodHead, "/"+e.hash, nil).Code)
	require.Contains(t, e.as(e.alice, "list", http.MethodGet, "/list/"+e.pubkey(e.alice), nil).Body.String(), e.hash)
	require.Equal(t, http.StatusNotFound, e.call(http.MethodGet, "/"+strings.Repeat("ab", 32), nil).Code, "never had it")
}

func emptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, entry := range entries {
		require.NoError(t, os.RemoveAll(filepath.Join(dir, entry.Name())))
	}
}

// The page says which category the moderator saw; a report that has changed
// since is not decided.
func TestReportAction_OnlyForWhatWasSeen(t *testing.T) {
	e := newPreserveEnv(t)
	id := e.report(e.hash, "other")
	require.Equal(t, http.StatusBadRequest, e.call(http.MethodPost, fmt.Sprintf("/admin/api/reports/%d/action", id), map[string]any{"action": "dismissed"}).Code)
	require.Equal(t, http.StatusOK, e.call(http.MethodPatch, fmt.Sprintf("/admin/api/reports/%d", id), map[string]string{"reason": "csam"}).Code)
	for _, action := range []string{"dismissed", "removed", "user_banned"} {
		require.Equal(t, http.StatusConflict, e.actSeeing(id, "other", action, e.pubkey(e.alice)).Code, action)
	}
	require.Equal(t, "pending", e.getReport(id).Status)
	require.Equal(t, http.StatusOK, e.actSeeing(id, "csam", "removed").Code)
}
