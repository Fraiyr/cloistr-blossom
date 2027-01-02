package gin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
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

type fullBatch struct{ core.BatchService }

func (fullBatch) Upload(context.Context, *core.BatchUploadRequest) (*core.BatchUploadResponse, error) {
	return nil, fmt.Errorf("quota check failed: %w", core.ErrQuotaExceeded)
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
		{"POST", "/batch/upload", NewBatchController(fullBatch{}, &fakeBlocklist{}, &fakeACR{}).BatchUpload, batchBody.String(), map[string]string{"Content-Type": batchType}},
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

// A quota that could not be read is not a full one.
func TestTusCreate_QuotaTroubleIsNotCalledFullStorage(t *testing.T) {
	for want, quotaErr := range map[string]error{
		"403 ACCESS_DENIED user is banned":         core.ErrUserBanned,
		"500 INTERNAL_ERROR failed to check quota": errors.New("database is down"),
	} {
		h, err := NewTusHandler(nil, quotaSays{err: quotaErr}, nil, nil, nil, TusConfig{Store: newTusTestStore(t)}, zap.NewNop())
		require.NoError(t, err)
		r := gin.New()
		r.POST("/files", func(c *gin.Context) { c.Set(ctxPubkey, "0d") }, h.tusCreate())
		require.Equal(t, want, answerCode(t, tusCreateRequest(r, "5")))
	}
}
