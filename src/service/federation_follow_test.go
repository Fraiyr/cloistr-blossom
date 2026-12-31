package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A relay that ends the subscription closes the channel, which then gives nil
// at once, for ever. That used to spin at full CPU and never came back.
func TestFollowRelay_SubscribesAgainWithoutSpinning(t *testing.T) {
	s := &federationService{log: zap.NewNop(), stopCh: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	var tries atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.followRelay(ctx, "wss://relay.invalid", 20*time.Millisecond, func(context.Context) (<-chan *nostr.Event, error) {
			if tries.Add(1) == 2 {
				return nil, errors.New("unreachable")
			}
			events := make(chan *nostr.Event)
			close(events)
			return events, nil
		})
	}()
	time.Sleep(400 * time.Millisecond) // waits of 20, 40, 80, 160 ms
	n := tries.Load()
	require.GreaterOrEqual(t, n, int64(3), "it tries again, also after a failure")
	require.LessOrEqual(t, n, int64(6), "with growing waits")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop with its context")
	}
}

// A lost connection is replaced, not handed out for ever.
func TestGetOrConnectRelay_ReplacesALostConnection(t *testing.T) {
	var accepted atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		if accepted.Add(1) == 1 {
			_ = conn.CloseNow() // the first one hangs up
			return
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(r.Context())
	}))
	defer srv.Close()
	s := &federationService{log: zap.NewNop(), relayConns: map[string]*nostr.Relay{}}
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	first, err := s.getOrConnectRelay(context.Background(), url)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !first.IsConnected() }, 5*time.Second, 10*time.Millisecond)
	second, err := s.getOrConnectRelay(context.Background(), url)
	require.NoError(t, err)
	defer second.Close()
	require.NotSame(t, first, second)
	require.True(t, second.IsConnected())
	same, err := s.getOrConnectRelay(context.Background(), url)
	require.NoError(t, err)
	require.Same(t, second, same, "a working one is kept")
}
