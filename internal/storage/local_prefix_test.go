package storage

import (
	"context"
	"strings"
	"testing"
)

func TestDeletePrefix_RefusesAnythingButOneFilesParts(t *testing.T) {
	s, err := NewLocalStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	if err := s.DeletePrefix(context.Background(), "hls/"+hash+"/"); err != nil {
		t.Errorf("nothing stored is not an error: %v", err)
	}
	for _, bad := range []string{"", "/", "hls/", "hls/" + hash, hash + "/", "hls/../" + hash + "/", "hls/" + hash[:63] + "/"} {
		if err := s.DeletePrefix(context.Background(), bad); err == nil {
			t.Errorf("prefix %q accepted", bad)
		}
	}
}
