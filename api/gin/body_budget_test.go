package gin

import (
	"bufio"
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
		release, err := startBody(ctx, 100<<20)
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
	release, err := startBody(ctx, 100<<20)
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
		r, err := startBody(uploadCtx("samekey", fmt.Sprintf("10.7.0.%d", i+1), bytes.NewReader(nil), 0), 0)
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err := startBody(uploadCtx("samekey", "10.7.0.99", bytes.NewReader(nil), 0), 0)
	require.ErrorIs(t, err, errTooManyUploads, "a fourth upload from one key")
	for i := 0; i < maxOpenUploads; i++ {
		r, err := startBody(uploadCtx(fmt.Sprintf("k%d", i), "10.6.0.1", bytes.NewReader(nil), 0), 0)
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err = startBody(uploadCtx("other", "10.6.0.1", bytes.NewReader(nil), 0), 0)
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
		r, err := startBody(uploadCtx("mailkey", fmt.Sprintf("10.4.0.%d", i+1), bytes.NewReader(nil), 0), 0)
		require.NoError(t, err, "upload %d by the listed service key", i+1)
		held = append(held, r)
	}
	for i := 0; i < 10; i++ {
		r, err := startBody(uploadCtx(fmt.Sprintf("person%d", i), "10.5.0.7", bytes.NewReader(nil), 0), 0)
		require.NoError(t, err, "upload %d from the listed service address", i+1)
		held = append(held, r)
	}
	// A person is still counted, wherever the upload comes from.
	for i := 0; i < maxOpenUploads; i++ {
		r, err := startBody(uploadCtx("person-x", "10.5.0.7", bytes.NewReader(nil), 0), 0)
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err := startBody(uploadCtx("person-x", "10.5.0.7", bytes.NewReader(nil), 0), 0)
	require.ErrorIs(t, err, errTooManyUploads)
	require.Error(t, setUploadExemptions(nil, []string{"not-a-network"}))
}

// An IPv6 customer sends from any address of a /64: counted as one.
func TestIPv6IsCountedByNetwork(t *testing.T) {
	require.Equal(t, countedAddr("2001:db8:1:2::1"), countedAddr("2001:db8:1:2:ffff::9"))
	require.NotEqual(t, countedAddr("2001:db8:1:2::1"), countedAddr("2001:db8:1:3::1"))
	require.Equal(t, "10.1.2.3", countedAddr("10.1.2.3"))
}

func shortBodyIdle(t *testing.T, d time.Duration) {
	t.Helper()
	old := bodyIdle
	bodyIdle = d
	t.Cleanup(func() { bodyIdle = old })
}

// The time limit must reach the connection through every middleware of the
// real server, on every path that reads an upload.
func TestStalledUploadIsCutOffByTheRealServer(t *testing.T) {
	e := newPreserveEnv(t)
	shortBodyIdle(t, 200*time.Millisecond)
	srv := httptest.NewServer(e.r)
	defer srv.Close()
	for path, action := range map[string]string{"/upload": "upload", "/media": "media"} {
		for _, length := range []string{"Content-Length: 5000000", "Transfer-Encoding: chunked"} {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nAuthorization: %s\r\n%s\r\n\r\n1\r\nx\r\n", path, e.authFor(e.alice, action, e.hash), length)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err, "%s, %s: still being read after 5 s", path, length)
			require.Equal(t, http.StatusRequestTimeout, res.StatusCode, "%s, %s", path, length)
		}
	}
}

// Both writers a middleware puts around the answer let the limit through.
func TestWrappedWritersReachTheConnection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(noStoreOnError(), func(c *gin.Context) { c.Writer = &refusableWriter{ResponseWriter: c.Writer} })
	r.GET("/", func(ctx *gin.Context) {
		if err := newBodyClock(ctx).set(time.Now().Add(time.Minute)); err != nil {
			ctx.String(http.StatusInternalServerError, err.Error())
		}
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	res, err := http.Get(srv.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
}

// The limit is on the body only: storing the file may take longer.
func TestTimeLimitEndsWithTheBody(t *testing.T) {
	shortBodyIdle(t, 100*time.Millisecond)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/", func(ctx *gin.Context) {
		release, ok := reserveBody(ctx, 100)
		if !ok {
			return
		}
		defer release()
		if _, err := io.ReadAll(ctx.Request.Body); err != nil {
			abortBodyError(ctx, err)
			return
		}
		select {
		case <-ctx.Request.Context().Done():
			ctx.Status(http.StatusInternalServerError)
		case <-time.After(400 * time.Millisecond):
			ctx.Status(http.StatusOK)
		}
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	put := func(body io.Reader) int {
		req, err := http.NewRequest(http.MethodPut, srv.URL, body)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		return res.StatusCode
	}
	require.Equal(t, http.StatusOK, put(http.NoBody), "an empty body, e.g. a repeated last step of a resumable upload")
	require.Equal(t, http.StatusOK, put(bytes.NewReader([]byte("hello"))))
	// A MultiReader has no known length: the limit is found while reading.
	require.Equal(t, http.StatusOK, put(io.MultiReader(bytes.NewReader([]byte("hello")))))
	require.Equal(t, http.StatusBadRequest, put(io.MultiReader(bytes.NewReader(make([]byte, 101)))))
}
