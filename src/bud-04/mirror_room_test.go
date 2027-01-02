package bud04_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	ginlib "github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/api/gin"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
	bud04 "git.aegis-hq.xyz/coldforge/cloistr-blossom/src/bud-04"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/hashing"
)

// A mirror through the real server gives its room in the memory budget back,
// whether the file is stored or refused. Its context is gin's, which never
// ends, so nothing may wait for that.
func TestMirrorGivesItsRoomBack(t *testing.T) {
	bud04.AllowLoopbackSources(t)
	ginlib.SetMode(ginlib.TestMode)
	svc, conf := bud04.NewMirrorTestServices(t, "TestMirrorGivesItsRoomBack", 4<<20)
	srv := httptest.NewServer(gin.SetupRoutes(svc, conf.CdnUrl, conf.AdminPubkey, conf, nil, zap.NewNop()))
	defer srv.Close()

	body := bytes.Repeat([]byte("x"), membudget.SmallFile) // counted in the large files' budget
	right, err := hashing.Hash(body)
	require.NoError(t, err)
	mirror := func(hash string) int {
		src, hits := bud04.BlobSource(t, body)
		ev := nostr.Event{Kind: 24242, CreatedAt: nostr.Now(), Content: "mirror", Tags: nostr.Tags{
			{"t", "upload"}, {"x", hash}, {"expiration", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)},
		}}
		require.NoError(t, ev.Sign(nostr.GeneratePrivateKey()))
		raw, err := json.Marshal(ev)
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPut, srv.URL+"/mirror", bytes.NewReader([]byte(`{"url":"`+src.String()+`"}`)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(raw))
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, int32(1), hits.Load(), "the source must have been fetched")
		return res.StatusCode
	}
	require.Equal(t, http.StatusBadRequest, mirror("00000000000000000000000000000000000000000000000000000000000000e5"))
	require.Equal(t, http.StatusOK, mirror(right))

	// Taking the whole budget works only if nothing is still held.
	release, ok := membudget.ReserveFile(1 << 40)
	require.True(t, ok, "a finished mirror still holds room")
	release()
}
