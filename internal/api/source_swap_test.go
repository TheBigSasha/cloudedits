package api

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A photo replaced by a symbolic link after it was indexed must not make the
// server stream the link's target, which may sit outside the library folder.
func TestSwappedSourceSymlinkIsNotFollowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links needs privileges on Windows")
	}
	srv, photoDir, assetID := newTestServer(t, "")
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("outside-the-library"), 0o600); err != nil {
		t.Fatal(err)
	}
	photo := filepath.Join(photoDir, "IMG_0001.JPG")
	if err := os.Remove(photo); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, photo); err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"original", "t2", "thumb"} {
		rec := (probe{path: "/assets/" + assetID + "/file?tier=" + tier}).do(srv)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "outside-the-library") {
			t.Errorf("tier %s: status %d served the link target", tier, rec.Code)
		}
	}
}
