// Package logging makes the server's logger. Every line goes through
// cloistr-common's logsafe, which takes out secrets, people's names and
// addresses, and shortens keys and hashes.
package logging

import (
	"io"
	"log/slog"
	"os"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-common/logsafe"
	"git.aegis-hq.xyz/coldforge/cloistr-common/logsafe/zapsafe"
)

// neverWritten are fields of ours that hold somebody else's words: what a
// foreign server answered (detail), a websocket client's text (data).
var neverWritten = []string{"detail", "data"}

// NewLog is the server's logger at level: debug, info, warn or error, empty is
// info. Any other value is info and an error for the caller to log; the logger
// can be used either way.
func NewLog(level string) (*zap.Logger, error) { return New(os.Stderr, level) }

// New is NewLog writing to w.
func New(w io.Writer, level string) (*zap.Logger, error) {
	l, err := logsafe.Level(level)
	return zap.New(zapsafe.ZapCore(logsafe.New(w, l, neverWritten...)), zap.AddCaller()), err
}

// CatchStandardLog sends what the standard library's log and slog packages
// write through the same door.
func CatchStandardLog() {
	slog.SetDefault(slog.New(logsafe.New(os.Stderr, slog.LevelInfo, neverWritten...)))
}
