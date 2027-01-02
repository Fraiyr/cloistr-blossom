package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"testing"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func storedDEKs(t *testing.T, database *sql.DB) map[string]string {
	t.Helper()
	rows, err := database.Query(`SELECT hash, encrypted_dek FROM blobs WHERE encryption_mode = 'server'`)
	if err != nil {
		t.Fatalf("read DEKs: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var h string
		var d sql.NullString
		if err := rows.Scan(&h, &d); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[h] = d.String
	}
	return out
}

func TestRewrapDEKs(t *testing.T) {
	ctx := context.Background()
	const pubkey = "0000000000000000000000000000000000000000000000000000000000000001"
	files := map[string][]byte{
		"00000000000000000000000000000000000000000000000000000000000000c1": []byte("old key one"),
		"00000000000000000000000000000000000000000000000000000000000000c2": []byte("old key two"),
		"00000000000000000000000000000000000000000000000000000000000000c3": []byte("old key three"),
	}
	const newKeyHash = "00000000000000000000000000000000000000000000000000000000000000c4"
	const brokenHash = "00000000000000000000000000000000000000000000000000000000000000c5"

	var first string
	for h := range files {
		first = h
		break
	}
	database, newService := encryptedBlobFixture(t, testKeyA, first, files[first])
	oldOnly := newService(mustEncryptor(t, testKeyA))
	for h, data := range files {
		if h == first {
			continue
		}
		if _, err := oldOnly.Save(ctx, pubkey, h, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeServer); err != nil {
			t.Fatalf("save %s: %v", h, err)
		}
	}
	if _, err := newService(mustEncryptor(t, testKeyB)).Save(ctx, pubkey, newKeyHash, "", 3, "text/plain", []byte("new"), 1, core.EncryptionModeServer); err != nil {
		t.Fatalf("save under new key: %v", err)
	}
	if _, err := oldOnly.Save(ctx, pubkey, brokenHash, "", 6, "text/plain", []byte("broken"), 1, core.EncryptionModeServer); err != nil {
		t.Fatalf("save broken: %v", err)
	}
	junk := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 60))
	if _, err := database.Exec(`UPDATE blobs SET encrypted_dek = $1 WHERE hash = $2`, junk, brokenHash); err != nil {
		t.Fatalf("damage DEK: %v", err)
	}

	rotated := mustEncryptor(t, testKeyB, testKeyA)
	before := storedDEKs(t, database)

	// Dry run: counts everything, writes nothing.
	dry, err := RewrapDEKs(ctx, database, rotated, false, 2, zap.NewNop())
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Total != 5 || dry.Current != 1 || dry.Previous != 3 || dry.Rewrapped != 0 || len(dry.Failed) != 1 || dry.Failed[0] != brokenHash {
		t.Fatalf("dry run report = %+v", dry)
	}
	if after := storedDEKs(t, database); len(after) != len(before) {
		t.Fatal("dry run changed rows")
	} else {
		for h, d := range before {
			if after[h] != d {
				t.Fatalf("dry run changed the DEK of %s", h)
			}
		}
	}

	// Apply, with a batch size that splits the rows across batches.
	applied, err := RewrapDEKs(ctx, database, rotated, true, 2, zap.NewNop())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Previous != 3 || applied.Rewrapped != 3 || len(applied.Changed) != 0 || len(applied.Failed) != 1 {
		t.Fatalf("apply report = %+v", applied)
	}
	after := storedDEKs(t, database)
	if after[brokenHash] != junk {
		t.Error("a DEK no key opens was modified")
	}
	if after[newKeyHash] != before[newKeyHash] {
		t.Error("a DEK already under the new key was rewritten")
	}

	// Every old-key file now downloads with only the new key.
	newOnly := newService(mustEncryptor(t, testKeyB))
	for h, data := range files {
		blob, err := newOnly.GetFromHash(ctx, h)
		if err != nil {
			t.Fatalf("GetFromHash %s with only the new key: %v", h, err)
		}
		if !bytes.Equal(blob.Blob, data) {
			t.Errorf("%s served %q, want %q", h, blob.Blob, data)
		}
	}

	// Rerun is a no-op.
	again, err := RewrapDEKs(ctx, database, rotated, true, 2, zap.NewNop())
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if again.Previous != 0 || again.Rewrapped != 0 || again.Current != 4 {
		t.Fatalf("rerun report = %+v", again)
	}
}

// A row whose DEK changes between the read and the write is left as it is
// and reported, not overwritten with a wrap of the DEK that was read.
func TestRewrapDEKs_ConcurrentChangeIsNotOverwritten(t *testing.T) {
	ctx := context.Background()
	const hash = "00000000000000000000000000000000000000000000000000000000000000d1"
	database, _ := encryptedBlobFixture(t, testKeyA, hash, []byte("data"))

	report := &RewrapReport{}
	err := writeRewrapped(ctx, database, "blobs", []rewrapRow{{hash: hash, wrapped: "not what is stored", rewrapped: "x"}}, report)
	if err != nil {
		t.Fatalf("writeRewrapped: %v", err)
	}
	if report.Rewrapped != 0 || len(report.Changed) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if storedDEKs(t, database)[hash] == "x" {
		t.Fatal("overwrote a row that changed under it")
	}
}

// A delete whose bytes are still there keeps the file's key; a new master key
// must cover it too, or a report could no longer open the file.
func TestRewrapDEKs_CoversDeletesNotFinished(t *testing.T) {
	ctx := context.Background()
	const hash = "00000000000000000000000000000000000000000000000000000000000000d1"
	database, _ := encryptedBlobFixture(t, testKeyA, hash, []byte("some bytes"))
	old := storedDEKs(t, database)[hash]
	if _, err := database.Exec(`INSERT INTO object_removals (hash, since, token, uploader_pubkey, encryption_mode, encrypted_dek) VALUES ($1, 1, 1, 'p', 'server', $2)`, hash, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DELETE FROM blobs`); err != nil {
		t.Fatal(err)
	}
	report, err := RewrapDEKs(ctx, database, mustEncryptor(t, testKeyB, testKeyA), true, 10, zap.NewNop())
	if err != nil || report.Rewrapped != 1 {
		t.Fatalf("report %+v, err %v", report, err)
	}
	var now string
	if err := database.QueryRow(`SELECT encrypted_dek FROM object_removals`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	if _, rewrapped, err := mustEncryptor(t, testKeyB).RewrapDEK(now); err != nil || rewrapped {
		t.Fatalf("the new key alone does not open it: rewrapped=%v err=%v", rewrapped, err)
	}
}
