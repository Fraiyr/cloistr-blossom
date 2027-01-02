package logging

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const secret = "s3cr3tP4ss"

// Connection settings reach the log at start and in driver errors, which quote
// the whole address. No form of them may show the password.
func TestConnectionSettingsShowNoPassword(t *testing.T) {
	_, parseErr := redis.ParseURL("redis://:" + secret + "@dragonfly:notaport")
	require.Error(t, parseErr)
	for _, setting := range []string{
		"redis://:" + secret + "@dragonfly.dragonfly.svc:6379",
		"redis://default:" + secret + "@dragonfly:6379/2",
		"postgres://blossom:" + secret + "@postgres-rw.db:5432/cloistr?sslmode=require",
		"postgres://postgres-rw.db:5432/cloistr?password=" + secret,
		"postgres://u:p@ss" + secret + "@host:5432/db",
		"host=db user=u password=" + secret + " dbname=x",
		"redis://:" + secret + "@host:notaport",
		parseErr.Error(),
	} {
		var out bytes.Buffer
		log, err := New(&out, "info")
		require.NoError(t, err)
		log.Info("connected to " + setting)
		log.Error("failed", zap.Error(fmt.Errorf("connect: %w", errors.New(setting))), zap.String("endpoint", setting))
		require.Contains(t, out.String(), "connect:")
		require.NotContains(t, out.String(), secret)
	}
}

func TestNewLog_UnknownLevelStillLogs(t *testing.T) {
	var out bytes.Buffer
	log, err := New(&out, "TRACE")
	require.Error(t, err)
	log.Info("here")
	require.Contains(t, out.String(), `"msg":"here"`)
	require.Contains(t, out.String(), `"caller":"logging/logging_test.go`)
}

func TestForeignWordsAreNotWritten(t *testing.T) {
	var out bytes.Buffer
	log, err := New(&out, "")
	require.NoError(t, err)
	log.Info("fetch failed", zap.String("detail", "Alice Example"), zap.String("data", "Alice Example"), zap.String("reason", "upstream"))
	require.NotContains(t, out.String(), "Alice")
	require.Contains(t, out.String(), "upstream")
}
