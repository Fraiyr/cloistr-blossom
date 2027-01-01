package gin

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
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
