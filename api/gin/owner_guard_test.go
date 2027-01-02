package gin

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"
)

// Anybody with a key could change the subtitles of anybody's video, start its
// conversion, or pin it.
func TestOwnerOnly_EveryRouteThatChangesAFilesExtras(t *testing.T) {
	e := newPreserveEnv(t)
	stranger := nostr.GeneratePrivateKey()
	const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"
	guarded := 0
	for _, rt := range e.paths {
		if rt[0] == http.MethodGet || rt[0] == http.MethodHead || rt[1] == "/:hash" {
			continue
		}
		guarded++
		at := func(hash string) string {
			return strings.NewReplacer(":hash", hash, ":lang", "en").Replace(rt[1])
		}
		action := "upload"
		if rt[0] == http.MethodDelete {
			action = "delete"
		}
		name := rt[0] + " " + rt[1]
		require.Equal(t, http.StatusForbidden, e.as(stranger, action, rt[0], at(e.hash), []byte(vtt)).Code, "%s by a stranger", name)
		// A token for this file used on another address.
		require.Equal(t, http.StatusForbidden, e.as(e.alice, action, rt[0], at(strings.Repeat("ab", 32)), []byte(vtt)).Code, "%s with a token for another file", name)
		require.NotEqual(t, http.StatusForbidden, e.as(e.alice, action, rt[0], at(e.hash), []byte(vtt)).Code, "%s by an owner", name)
	}
	require.Equal(t, 7, guarded)
}

func TestSubtitles_OwnerOnlyAndLimited(t *testing.T) {
	e := newPreserveEnv(t)
	const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"
	path := "/" + e.hash + "/subtitles/"
	require.Equal(t, http.StatusOK, e.as(e.alice, "upload", http.MethodPut, path+"en", []byte(vtt)).Code)
	stranger := nostr.GeneratePrivateKey()
	require.Equal(t, http.StatusForbidden, e.as(stranger, "upload", http.MethodPut, path+"en", []byte(vtt+"changed")).Code)
	require.Equal(t, http.StatusForbidden, e.as(stranger, "delete", http.MethodDelete, path+"en", nil).Code)
	got := e.call(http.MethodGet, path+"en", nil)
	require.Equal(t, http.StatusOK, got.Code)
	require.Contains(t, got.Body.String(), "hello")
	require.NotContains(t, got.Body.String(), "changed")

	big := vtt + strings.Repeat("x", maxSubtitleBytes)
	require.Equal(t, http.StatusRequestEntityTooLarge, e.as(e.alice, "upload", http.MethodPut, path+"de", []byte(big)).Code)
	require.Equal(t, http.StatusBadRequest, e.as(e.alice, "upload", http.MethodPut, path+"not_a_language", []byte(vtt)).Code)
	require.Equal(t, http.StatusForbidden, e.as(e.bob, "delete", http.MethodDelete, path+"en", nil).Code, "a later owner may not while the first uploader owns it")
	// Once the first uploader has deleted it, the oldest remaining owner may.
	require.Equal(t, http.StatusOK, e.as(e.alice, "delete", http.MethodDelete, "/"+e.hash, nil).Code)
	require.Equal(t, http.StatusOK, e.as(e.bob, "delete", http.MethodDelete, path+"en", nil).Code, "the oldest owner after the first uploader left")
}

// Anybody can download a public file and upload it again, which makes them an
// owner. That must not let them change what everybody sees of it.
func TestSteward_AStrangerWhoUploadsTheSameBytesChangesNothingForOthers(t *testing.T) {
	e := newPreserveEnv(t)
	const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"
	stranger := nostr.GeneratePrivateKey()
	require.Equal(t, http.StatusOK, e.as(stranger, "upload", http.MethodPut, "/upload", e.data).Code, "now an owner too")
	for _, c := range []struct{ method, path, action string }{
		{http.MethodPut, "/" + e.hash + "/subtitles/en", "upload"},
		{http.MethodDelete, "/" + e.hash + "/subtitles/en", "delete"},
		{http.MethodPost, "/" + e.hash + "/pin", "upload"},
		{http.MethodDelete, "/" + e.hash + "/pin", "delete"},
		{http.MethodPost, "/" + e.hash + "/torrent", "upload"},
		{http.MethodDelete, "/" + e.hash + "/torrent", "delete"},
	} {
		require.Equal(t, http.StatusForbidden, e.as(stranger, c.action, c.method, c.path, []byte(vtt)).Code, "%s %s by a co-owner who came later", c.method, c.path)
	}
	require.NotEqual(t, http.StatusForbidden, e.as(stranger, "upload", http.MethodPost, "/"+e.hash+"/transcode", nil).Code, "conversion stays with every owner")
}

// A banned key could not upload, but could still add to a file it owns. It may
// still take things away, as it may delete the file itself.
func TestBlockedKey_MayNotAddToAFileItOwns(t *testing.T) {
	e := newPreserveEnv(t)
	const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"
	require.Equal(t, http.StatusOK, e.as(e.alice, "upload", http.MethodPut, "/"+e.hash+"/subtitles/en", []byte(vtt)).Code)
	pk, err := nostr.GetPublicKey(e.alice)
	require.NoError(t, err)
	w := e.call(http.MethodPost, "/admin/api/blocklist", map[string]string{"pubkey": pk, "reason": "abuse"})
	require.Less(t, w.Code, 300, w.Body.String())

	added := 0
	for _, rt := range e.paths {
		if rt[0] != http.MethodPut && rt[0] != http.MethodPost {
			continue
		}
		added++
		path := strings.NewReplacer(":hash", e.hash, ":lang", "de").Replace(rt[1])
		got := e.as(e.alice, "upload", rt[0], path, []byte(vtt))
		require.Equal(t, http.StatusForbidden, got.Code, "%s %s: %s", rt[0], rt[1], got.Body)
		require.Contains(t, got.Body.String(), blockedUploaderMessage, "%s %s", rt[0], rt[1])
	}
	require.Equal(t, 4, added)
	require.Equal(t, http.StatusNotFound, e.call(http.MethodGet, "/"+e.hash+"/subtitles/de", nil).Code)
	require.Equal(t, http.StatusOK, e.as(e.alice, "delete", http.MethodDelete, "/"+e.hash+"/subtitles/en", nil).Code)
	require.Equal(t, http.StatusOK, e.as(e.alice, "delete", http.MethodDelete, "/"+e.hash, nil).Code)
}

// The scanner is switched off in code, yet the server said it was there.
func TestAIModeration_NotAdvertisedWhileItCannotRun(t *testing.T) {
	e := newPreserveEnv(t)
	w := e.call(http.MethodGet, "/.well-known/blossom", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"content_moderation":false`)
}
