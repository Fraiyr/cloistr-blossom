// Command copy-db-objects copies into the object store every file whose bytes
// exist only in the database's blobs table. It reads the same config.yml as
// the server. It only adds objects: an object already there is never
// written, and nothing is deleted or changed in the database. Each copy is
// checked against the file's hash before writing and read back after.
//
// It is a dry run unless -apply is given, and -apply works only on an S3
// store: without a storage setting the config falls back to a local folder,
// where copies would be lost with the pod. Run it as its own Job, once every
// server holds the hash while it removes an object, never in a live pod.
//
// It prints the store it uses. It prints counts only, never a
// hash or an owner. Exit status is 0 when nothing needs attention, 1
// otherwise. Safe to run again: files already copied are skipped.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/logging"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

func main() {
	configPath := flag.String("config", "config.yml", "server config file")
	apply := flag.Bool("apply", false, "copy the missing objects (default: dry run)")
	flag.Parse()
	logging.CatchStandardLog()

	conf, err := config.NewConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	kind, where, err := storeName(conf)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("object store: %s, %s\n", kind, where)
	if *apply && kind != "s3" {
		log.Fatal("refusing -apply: the object store is not S3; check the storage section of the config")
	}

	// Without the master key, server-encrypted files cannot be verified and
	// are counted, not copied.
	var enc *encryption.Encryptor
	if conf.Encryption.Enabled && conf.Encryption.MasterKey != "" {
		enc, err = encryption.NewEncryptor(conf.Encryption.MasterKey, conf.Encryption.PreviousMasterKeys...)
		if err != nil {
			log.Fatalf("load master keys: %v", err)
		}
	}

	dbConfig := db.DBConfig{
		Driver:   conf.Database.Driver,
		Host:     conf.Database.Postgres.Host,
		Port:     conf.Database.Postgres.Port,
		User:     conf.Database.Postgres.User,
		Password: conf.Database.Postgres.Password,
		Database: conf.Database.Postgres.Database,
		SSLMode:  conf.Database.Postgres.SSLMode,
	}
	if conf.Database.Driver == "sqlite" || conf.Database.Driver == "" {
		dbConfig.Driver = "sqlite"
		dbConfig.DSN = conf.GetDatabasePath()
	}
	database, err := db.OpenDBWithConfig(dbConfig)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer database.Close()

	ctx := context.Background()
	store, err := service.OpenStorageBackend(ctx, conf, zap.NewNop())
	if err != nil {
		log.Fatalf("open object store: %v", err)
	}

	r, err := service.BackfillObjects(ctx, database, store, enc, *apply)
	mode := "dry run"
	if *apply {
		mode = "apply"
	}
	fmt.Printf("%s: %d files; %d already in the object store (%d of them differ from the database copy); %d with no database bytes; %d failed the hash check; %d server-encrypted that no key opens; %d would be copied; %d copied and read back; %d copied but read back different; %d errors\n",
		mode, r.Total, r.Present, r.PresentDiffers, r.Empty, r.SourceMismatch, r.CannotVerify, r.WouldCopy, r.Copied, r.CopyMismatch, len(r.Errors))
	for _, e := range r.Errors {
		fmt.Printf("error: %s\n", e)
	}
	if err != nil {
		log.Fatalf("stopped early: %v", err)
	}
	if !r.Clean() {
		os.Exit(1)
	}
}

// storeName says which object store the config names, in words for the output.
func storeName(conf *config.Config) (kind, where string, err error) {
	switch conf.Storage.Backend {
	case "s3":
		if conf.Storage.S3.Bucket == "" {
			return "", "", errors.New("storage.s3.bucket is empty")
		}
		return "s3", "bucket " + conf.Storage.S3.Bucket + " at " + conf.Storage.S3.Endpoint, nil
	case "local", "":
		return "local folder", conf.Storage.Local.Path, nil
	default:
		return "", "", fmt.Errorf("unknown storage backend %q", conf.Storage.Backend)
	}
}
