package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Without a storage setting the config means a local folder. The tool must
// say so, and must not claim to have copied anything there.
func TestRefusesToApplyOutsideS3(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tool")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	conf := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(conf, []byte("database:\n  driver: sqlite\n  sqlite:\n    path: "+dir+"/x.sqlite3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-config", conf, "-apply")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("exit 0 without S3:\n%s", out)
	}
	if !strings.Contains(string(out), "object store: local folder") || !strings.Contains(string(out), "refusing -apply") {
		t.Errorf("output does not say why:\n%s", out)
	}
	if _, err := os.Stat(dir + "/x.sqlite3"); err == nil {
		t.Error("it went on to open the database")
	}
}
