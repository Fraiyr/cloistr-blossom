package service

import (
	"context"
	"encoding/json"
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

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// A relay can take an event and hang up before its OK. The next try must send
// that same event, or the file is announced twice.
func TestPublishRetry_SendsTheSameEventAgain(t *testing.T) {
	got := make(chan nostr.Event, 4)
	var tries atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, msg, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var parts []json.RawMessage
		var ev nostr.Event
		if json.Unmarshal(msg, &parts) != nil || len(parts) != 2 || json.Unmarshal(parts[1], &ev) != nil {
			return
		}
		try := tries.Add(1)
		got <- ev
		if try == 1 {
			return // taken, and no OK
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`["OK","`+ev.ID+`",true,""]`))
		_, _, _ = conn.Read(r.Context())
	}))
	defer srv.Close()

	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/f.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	defer database.Close()
	fed, err := NewFederationService(config.FederationConfig{
		Enabled: true, Mode: "publish", ServerNsec: nostr.GeneratePrivateKey(),
		RelayURLs:   []string{"ws" + strings.TrimPrefix(srv.URL, "http")},
		WorkerCount: 1, BatchSize: 1, RetryAttempts: 2,
		RetryDelay: "1100ms", // over a second, so a newly made event has another time
	}, "https://files.example", db.New(database), nil, 0, zap.NewNop())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, fed.Start(ctx))
	defer func() { cancel(); _ = fed.Stop() }()

	require.NoError(t, fed.PublishBlobAsync(ctx, &core.Blob{Sha256: strings.Repeat("ab", 32), Type: "image/png", Size: 5}))
	next := func() nostr.Event {
		select {
		case ev := <-got:
			return ev
		case <-time.After(20 * time.Second):
			t.Fatal("the relay got no event")
			return nostr.Event{}
		}
	}
	first, second := next(), next()
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, first.Sig, second.Sig)
	require.Eventually(t, func() bool {
		events, err := fed.GetEventHistory(ctx, "publish", 10, 0)
		if err != nil {
			return false
		}
		for _, e := range events {
			if e.Status == "published" {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "the second try is recorded as published")
}
