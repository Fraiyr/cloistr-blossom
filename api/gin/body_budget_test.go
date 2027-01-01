package gin

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
)

// A caller who announces a body and then stops sending is cut off once
// nothing has arrived for bodyIdle, and gives its reservation back.
func TestUploadBodyWithoutProgressIsCutOff(t *testing.T) {
	old := bodyIdle
	bodyIdle = 200 * time.Millisecond
	t.Cleanup(func() { bodyIdle = old })
	gin.SetMode(gin.TestMode)
	r := gin.New()
	got := make(chan error, 1)
	r.PUT("/upload", func(ctx *gin.Context) {
		release, ok := reserveBody(ctx, 100<<20)
		if !ok {
			return
		}
		defer release()
		_, err := io.ReadAll(ctx.Request.Body)
		got <- err
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	fmt.Fprintf(conn, "PUT /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 104857600\r\n\r\nx")
	select {
	case err := <-got:
		require.Error(t, err, "a stalled body must fail")
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled body was still being read after 5 s")
	}
	_ = http.StatusOK
}

// uploadCtx is a gin context for an upload from key and address whose body
// is r, announcing length bytes.
func uploadCtx(key, addr string, r io.Reader, length int64) *gin.Context {
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPut, "/upload", r)
	req.ContentLength = length
	req.RemoteAddr = addr + ":4000"
	ctx.Request = req
	ctx.Set("pk", key)
	return ctx
}

// cloistr-audit: fill the server with announcements that send (almost)
// nothing; a download and a normal upload must still go through.
func TestStalledAnnouncementsHoldOnlyWhatArrived(t *testing.T) {
	var releases []func()
	var writers []*io.PipeWriter
	var readers sync.WaitGroup
	for i := 0; i < 300; i++ {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		ctx := uploadCtx(fmt.Sprintf("key%d", i), fmt.Sprintf("10.9.%d.%d", i/250, i%250+1), pr, 100<<20)
		release, err := startBody(ctx)
		require.NoError(t, err)
		releases = append(releases, release)
		body := ctx.Request.Body
		readers.Add(1)
		go func() { defer readers.Done(); _, _ = io.ReadAll(body) }() // one byte, then waits
		go func() { _, _ = pw.Write([]byte("x")) }()
	}
	t.Cleanup(func() {
		for _, pw := range writers {
			pw.Close()
		}
		readers.Wait() // as a handler does: the read ends before the room is given back
		for _, r := range releases {
			r()
		}
	})
	time.Sleep(200 * time.Millisecond)

	// A normal 3 MB upload from someone else.
	ctx := uploadCtx("normal", "10.8.0.1", bytes.NewReader(make([]byte, 3<<20)), 3<<20)
	release, err := startBody(ctx)
	require.NoError(t, err)
	got, err := io.ReadAll(ctx.Request.Body)
	require.NoError(t, err, "a normal upload after 300 stalled announcements")
	require.Len(t, got, 3<<20)
	release()
	// A large download.
	r, ok := membudget.ReserveFile(100 << 20)
	require.True(t, ok, "a download after 300 stalled announcements")
	r()
}

func TestAtMostThreeUploadsPerKeyAndPerAddress(t *testing.T) {
	var held []func()
	defer func() {
		for _, r := range held {
			r()
		}
	}()
	for i := 0; i < maxOpenUploads; i++ {
		r, err := startBody(uploadCtx("samekey", fmt.Sprintf("10.7.0.%d", i+1), bytes.NewReader(nil), 0))
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err := startBody(uploadCtx("samekey", "10.7.0.99", bytes.NewReader(nil), 0))
	require.ErrorIs(t, err, errTooManyUploads, "a fourth upload from one key")
	for i := 0; i < maxOpenUploads; i++ {
		r, err := startBody(uploadCtx(fmt.Sprintf("k%d", i), "10.6.0.1", bytes.NewReader(nil), 0))
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err = startBody(uploadCtx("other", "10.6.0.1", bytes.NewReader(nil), 0))
	require.ErrorIs(t, err, errTooManyUploads, "a fourth upload from one address")
}

// Mail stores every attachment under one service key, Stash hands on
// everybody's uploads from one address: listed services are not counted.
func TestListedServicesAreNotCounted(t *testing.T) {
	require.NoError(t, setUploadExemptions([]string{"MAILKEY"}, []string{"10.5.0.0/24"}))
	t.Cleanup(func() { _ = setUploadExemptions(nil, nil) })
	var held []func()
	defer func() {
		for _, r := range held {
			r()
		}
	}()
	for i := 0; i < 10; i++ {
		r, err := startBody(uploadCtx("mailkey", fmt.Sprintf("10.4.0.%d", i+1), bytes.NewReader(nil), 0))
		require.NoError(t, err, "upload %d by the listed service key", i+1)
		held = append(held, r)
	}
	for i := 0; i < 10; i++ {
		r, err := startBody(uploadCtx(fmt.Sprintf("person%d", i), "10.5.0.7", bytes.NewReader(nil), 0))
		require.NoError(t, err, "upload %d from the listed service address", i+1)
		held = append(held, r)
	}
	// A person is still counted, wherever the upload comes from.
	for i := 0; i < maxOpenUploads; i++ {
		r, err := startBody(uploadCtx("person-x", "10.5.0.7", bytes.NewReader(nil), 0))
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err := startBody(uploadCtx("person-x", "10.5.0.7", bytes.NewReader(nil), 0))
	require.ErrorIs(t, err, errTooManyUploads)
	require.Error(t, setUploadExemptions(nil, []string{"not-a-network"}))
}
