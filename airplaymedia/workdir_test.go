package airplaymedia

import (
	"path/filepath"
	"testing"
)

// The default root must not be tmpfs /tmp, which a movie copy fills.
func TestPrepareDefaultWorkRootIsUserCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache)
	t.Setenv("LocalAppData", cache)
	e := fakeEnv{have: true, streams: h264AAC("matroska")}
	e.install(t)
	p, err := Prepare(t.Context(), Request{Media: "/m/movie.mkv", EmbeddedSubtitle: -1})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	defer p.Cleanup()
	root := DefaultWorkRoot()
	if rel, err := filepath.Rel(root, e.job.Dir()); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("job dir %s outside %s", e.job.Dir(), root)
	}
	if rel, err := filepath.Rel(cache, root); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("DefaultWorkRoot() = %s, want inside the user cache %s", root, cache)
	}
}
