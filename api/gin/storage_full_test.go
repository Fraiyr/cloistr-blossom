package gin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// quotaSays answers every quota check with err.
type quotaSays struct {
	core.QuotaService
	err error
}

func (q quotaSays) CheckQuota(context.Context, string, int64) error { return q.err }

// fullServices is an upload's services with an account that is full.
type fullServices struct{ mediaTestServices }

func (fullServices) Mime() core.MimeTypeService { return anyMime{} }

func (s fullServices) Settings() core.SettingService {
	return anySize{s.mediaTestServices.Settings()}
}

type anySize struct{ core.SettingService }

func (anySize) ValidateFileSizeMaxBytes(context.Context, int) error { return nil }

type anyMime struct{ core.MimeTypeService }

func (anyMime) IsAllowed(context.Context, string) error { return nil }

// batchSays fails every batch with err.
type batchSays struct {
	core.BatchService
	err error
}

func (b batchSays) Upload(context.Context, *core.BatchUploadRequest) (*core.BatchUploadResponse, error) {
	return nil, fmt.Errorf("quota check failed: %w", b.err)
}

func answerCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Code, Message string }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	return fmt.Sprintf("%d %s %s", w.Code, body.Code, body.Message)
}

// However a file is sent, a full account gets the same answer, by which an
// app can say that the storage is full.
func TestFullStorageHasOneAnswerOnEveryUploadPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const pk = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"
	media := mediaTestServices{acr: &recordingACR{}, blobs: &recordingBlobs{}, quota: fullQuota{}}
	svc := fullServices{media}
	batchBody, batchType := batchUploadBody(t)
	tus, err := NewTusHandler(nil, fullQuota{}, nil, nil, nil, TusConfig{Store: newTusTestStore(t)}, zap.NewNop())
	require.NoError(t, err)

	for _, tc := range []struct {
		method, path string
		h            gin.HandlerFunc
		body         string
		hdr          map[string]string
	}{
		{"PUT", "/upload", uploadBlob(svc, "http://localhost"), "hello", nil},
		{"PUT", "/mirror", mirrorBlob(svc, "http://localhost"), `{"url":"https://files.example/a"}`, nil},
		{"POST", "/files", tus.tusCreate(), "", map[string]string{"Upload-Length": "5"}},
		{"POST", "/batch/upload", NewBatchController(batchSays{err: core.ErrQuotaExceeded}, &fakeBlocklist{}, &fakeACR{}).BatchUpload, batchBody.String(), map[string]string{"Content-Type": batchType}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := gin.New()
			r.Handle(tc.method, tc.path, func(c *gin.Context) { c.Set("pk", pk); c.Set(ctxPubkey, pk); c.Set("x", xHashA) }, tc.h)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			for k, v := range tc.hdr {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, "402 QUOTA_EXCEEDED storage quota exceeded", answerCode(t, w))
		})
	}
	t.Run("/media", func(t *testing.T) {
		require.Equal(t, "402 QUOTA_EXCEEDED storage quota exceeded", answerCode(t, serveMedia(t, media, pk)))
	})
}

// An account that could not be checked is neither full nor refused: every
// path says to try again, and none tells the inner error.
func TestUncheckedAccountIsToldToTryAgain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const pk = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"
	down := fmt.Errorf("check: %w", core.ErrAccountUnavailable)
	const want = "503 SERVICE_UNAVAILABLE storage is temporarily unavailable; try again shortly"

	for name, media := range map[string]mediaTestServices{
		"access": {acr: &recordingACR{deny: down}, blobs: &recordingBlobs{}, quota: quotaSays{}},
		"quota":  {acr: &recordingACR{}, blobs: &recordingBlobs{}, quota: quotaSays{err: down}},
	} {
		svc := fullServices{media}
		tus, err := NewTusHandler(nil, media.quota, nil, media.acr, nil, TusConfig{Store: newTusTestStore(t)}, zap.NewNop())
		require.NoError(t, err)
		batchBody, batchType := batchUploadBody(t)
		check := func(path string, w *httptest.ResponseRecorder) {
			t.Run(name+path, func(t *testing.T) {
				require.Equal(t, want, answerCode(t, w))
				require.Equal(t, "5", w.Header().Get("Retry-After"))
			})
		}
		send := func(method, path, body string, hdr map[string]string, h gin.HandlerFunc) {
			r := gin.New()
			r.Handle(method, path, func(c *gin.Context) { c.Set("pk", pk); c.Set(ctxPubkey, pk); c.Set("x", xHashA) }, h)
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			check(path, w)
		}
		send("PUT", "/upload", "hello", nil, uploadBlob(svc, "http://localhost"))
		send("PUT", "/mirror", `{"url":"https://files.example/a"}`, nil, mirrorBlob(svc, "http://localhost"))
		send("POST", "/files", "", map[string]string{"Upload-Length": "5"}, tus.tusCreate())
		send("POST", "/batch/upload", batchBody.String(), map[string]string{"Content-Type": batchType},
			NewBatchController(batchSays{err: media.quota.CheckQuota(context.Background(), pk, 1)}, &fakeBlocklist{}, media.acr).BatchUpload)
		check("/media", serveMedia(t, media, pk))
	}
}

// A finished resumable upload used to be thrown away when the access check
// could not be made at that moment.
func TestTusFinish_KeepsTheUploadWhenTheAccountCannotBeChecked(t *testing.T) {
	acr := &recordingACR{}
	blobs := &tusSaveRecorder{}
	h, err := NewTusHandler(blobs, nil, nil, acr, nil, TusConfig{Store: newTusTestStore(t)}, zap.NewNop())
	require.NoError(t, err)
	r := gin.New()
	RegisterTusRoutes(r, h, func(c *gin.Context) { c.Set(ctxPubkey, failClosedPK) }, zap.NewNop())
	created := tusCreateRequest(r, "5")
	require.Equal(t, 201, created.Code, created.Body.String())
	id := path.Base(created.Header().Get("Location"))

	acr.deny = core.ErrAccountUnavailable
	w := tusPatch(r, id, 0, "hello")
	require.Equal(t, 503, w.Code, w.Body.String())
	require.False(t, blobs.saved)

	acr.deny = nil
	w = tusPatch(r, id, 0, "hello")
	require.Equal(t, 204, w.Code, w.Body.String())
	require.True(t, blobs.saved, "the retry finishes the same upload")
}

func TestTusCreate_BannedKeyIsNotCalledFull(t *testing.T) {
	h, err := NewTusHandler(nil, quotaSays{err: core.ErrUserBanned}, nil, nil, nil, TusConfig{Store: newTusTestStore(t)}, zap.NewNop())
	require.NoError(t, err)
	r := gin.New()
	r.POST("/files", func(c *gin.Context) { c.Set(ctxPubkey, "0d") }, h.tusCreate())
	require.Equal(t, "403 ACCESS_DENIED user is banned", answerCode(t, tusCreateRequest(r, "5")))
}
