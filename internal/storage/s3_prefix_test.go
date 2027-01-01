package storage

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeS3 answers ListObjectsV2 one key per page, and DeleteObject.
type fakeS3 struct {
	mu   sync.Mutex
	keys []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodDelete {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
		w.WriteHeader(http.StatusNoContent)
		return
	}
	q := r.URL.Query()
	type object struct{ Key string }
	page := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []object
	}{}
	var match []string
	for _, k := range f.keys {
		if strings.HasPrefix(k, q.Get("prefix")) && k > q.Get("continuation-token") {
			match = append(match, k)
		}
	}
	slices.Sort(match)
	if len(match) > 0 {
		page.Contents = []object{{match[0]}}
	}
	if len(match) > 1 {
		page.IsTruncated, page.NextContinuationToken = true, match[0]
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(page)
}

func TestS3DeletePrefix_TakesAllPagesAndNothingElse(t *testing.T) {
	ctx := context.Background()
	mine, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	key := (&S3Storage{}).objectKey
	keep := []string{key(mine), key("dash/" + mine + "/manifest.mpd"), key("hls/" + other + "/master.m3u8")}
	fake := &fakeS3{keys: append([]string{
		key("hls/" + mine + "/master.m3u8"), key("hls/" + mine + "/720p/segment_000.ts"), key("hls/" + mine + "/720p/segment_001.ts"),
	}, keep...)}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s, err := NewS3Storage(ctx, S3Config{Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKey: "k", SecretKey: "s", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePrefix(ctx, "hls/"+mine+"/"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fake.keys, keep) {
		t.Errorf("left %q, want %q", fake.keys, keep)
	}
}

func TestS3List_NamesAreThoseGivenToPut(t *testing.T) {
	ctx := context.Background()
	hash := strings.Repeat("c", 64)
	names := []string{hash, "hls/" + hash + "/720p/segment_000.ts", "tus-1-0-ab"}
	key := (&S3Storage{}).objectKey
	fake := &fakeS3{}
	for _, n := range names {
		fake.keys = append(fake.keys, key(n))
	}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s, err := NewS3Storage(ctx, S3Config{Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKey: "k", SecretKey: "s", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := s.List(ctx, func(o Object) error { got = append(got, o.Name); return nil }); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Errorf("got %q, want %q", got, names)
	}
}
