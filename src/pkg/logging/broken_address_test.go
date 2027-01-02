package logging_test

import (
	"bytes"
	"strings"
	"testing"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/logging"
)

// A library that cannot read an address quotes the piece it stumbled over,
// and that piece can be part of the password.
func TestABrokenAddressKeepsItsPasswordOutOfTheLog(t *testing.T) {
	errs := map[string]error{}
	for name, url := range map[string]string{
		"cache, slash in the password":   "redis://:Hunter2Kx/Zebra9Qw@cache.example:6379",
		"cache, percent in the password": "redis://:Hunter2Kx%Zebra9Qw@cache.example:6379",
		"cache, hash in the password":    "redis://:Hunter2Kx#Zebra9Qw@cache.example:6379",
		"cache, space in the password":   "redis://:Hunter2Kx Zebra9Qw@cache.example:6379",
	} {
		_, errs[name] = cache.NewRedisCache(url, "x:")
	}
	for name, password := range map[string]string{
		"database, space in the password": "Hunter2Kx Zebra9Qw",
		"database, quote in the password": "'Hunter2Kx' Zebra9Qw",
	} {
		_, errs[name] = db.NewDBWithConfig(db.DBConfig{
			Driver: "postgres", Host: "127.0.0.1", Port: 1, User: "u", Password: password, Database: "d", SSLMode: "disable",
		}, "../../../db/migrations")
	}
	for name, err := range errs {
		t.Run(name, func(t *testing.T) {
			if err == nil {
				t.Fatal("the address was accepted")
			}
			var out bytes.Buffer
			log, _ := logging.New(&out, "debug")
			log.Warn("failed", zap.Error(err))
			log.Error(err.Error())
			if out.Len() == 0 {
				t.Fatal("nothing was logged")
			}
			for _, piece := range []string{"Hunter2Kx", "Zebra9Qw"} {
				if strings.Contains(out.String(), piece) {
					t.Errorf("the log holds %q: %s", piece, out.String())
				}
			}
		})
	}
}
