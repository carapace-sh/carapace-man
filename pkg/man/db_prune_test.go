package man

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCacheFile(t *testing.T, dir, name string, modTime time.Time, size int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := make([]byte, size)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return path
}

func withCacheLimits(t *testing.T, maxAge time.Duration, maxSize int64) {
	t.Helper()
	oldAge, oldSize := cacheMaxAge, cacheMaxSize
	cacheMaxAge, cacheMaxSize = maxAge, maxSize
	t.Cleanup(func() { cacheMaxAge, cacheMaxSize = oldAge, oldSize })
}

func TestPruneCacheDir_OldVersionsRemoved(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := writeCacheFile(t, dir, "aws.a1a1a1a1.bbbb1111.db", now.Add(-2*time.Hour), 100)
	fresh := writeCacheFile(t, dir, "aws.c2c2c2c2.dddd2222.db", now.Add(-time.Minute), 100)
	other := writeCacheFile(t, dir, "gcloud.e1e1e1e1.ffff1111.db", now.Add(-time.Hour), 100)

	pruneCacheDir(dir, "")

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("expected old version to be removed, err: %v", err)
	}
	for _, path := range []string{fresh, other} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to be kept: %v", filepath.Base(path), err)
		}
	}
}

func TestPruneCacheDir_KeepsEntry(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	older := writeCacheFile(t, dir, "aws.a1a1a1a1.bbbb1111.db", now.Add(-2*time.Hour), 100)
	keep := writeCacheFile(t, dir, "aws.c2c2c2c2.dddd2222.db", now.Add(-time.Minute), 100)

	pruneCacheDir(dir, keep)

	if _, err := os.Stat(keep); err != nil {
		t.Errorf("expected kept entry to survive: %v", err)
	}
	if _, err := os.Stat(older); !os.IsNotExist(err) {
		t.Errorf("expected older version to be removed, err: %v", err)
	}
}

func TestPruneCacheDir_AgeLimit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	aged := writeCacheFile(t, dir, "aws.a1a1a1a1.bbbb1111.db", now.Add(-72*time.Hour), 100)
	recent := writeCacheFile(t, dir, "gcloud.e1e1e1e1.ffff1111.db", now.Add(-time.Minute), 100)

	withCacheLimits(t, 24*time.Hour, 1<<40)
	pruneCacheDir(dir, "")

	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("expected aged entry to be removed, err: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("expected recent entry to be kept: %v", err)
	}
}

func TestPruneCacheDir_TempFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	stale := writeCacheFile(t, dir, ".carapace-db-stale", now.Add(-2*time.Hour), 100)
	active := writeCacheFile(t, dir, ".carapace-db-active", now.Add(-time.Minute), 100)

	pruneCacheDir(dir, "")

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("expected stale temp file to be removed, err: %v", err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Errorf("expected active temp file to be kept: %v", err)
	}
}

func TestPruneCacheDir_SizeLimit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	a := writeCacheFile(t, dir, "aws.a1a1a1a1.bbbb1111.db", now.Add(-3*time.Hour), 300)
	b := writeCacheFile(t, dir, "gcloud.e1e1e1e1.ffff1111.db", now.Add(-2*time.Hour), 300)
	c := writeCacheFile(t, dir, "jj.e2e2e2e2.aaaa2222.db", now.Add(-time.Hour), 300)

	withCacheLimits(t, 24*time.Hour, 500)
	pruneCacheDir(dir, "")

	for _, path := range []string{a, b} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be evicted, err: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(c); err != nil {
		t.Errorf("expected newest entry to be kept: %v", err)
	}
}

func TestEnsureDecompressedDB_PrunesOnHit(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", tmp)
	withCacheLimits(t, 24*time.Hour, 1<<40)
	cacheDir := filepath.Join(tmp, "carapace", "man")

	src := filepath.Join(tmp, "src.db.zst")
	plain := filepath.Join(tmp, "src.db")
	if err := os.WriteFile(plain, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := compressZstdDB(plain, src); err != nil {
		t.Fatal(err)
	}
	path, err := ensureDecompressedDB(src)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != cacheDir {
		t.Fatalf("expected cache entry in %v, got %v", cacheDir, path)
	}

	aged := writeCacheFile(t, cacheDir, "other.a1a1a1a1.bbbb1111.db", time.Now().Add(-72*time.Hour), 100)
	if _, err := ensureDecompressedDB(src); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("expected aged entry to be pruned on cache hit, err: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected hit entry to survive: %v", err)
	}
}

func TestParseCacheName(t *testing.T) {
	cases := map[string]struct {
		base string
		ok   bool
	}{
		"aws.a1a1a1a1.bbbb1111.db":                             {"aws", true},
		"carapace-man-425418413.89443efcafdfcdda.db":           {"", false},
		"carapace-merged.4a0822b26bb6c2c8.e821439fcd4480f6.db": {"carapace-merged", true},
		"carapace.db": {"", false},
		"src1.b4d8ddb3c71ad5d8.db51b78b9b95fa1f.db": {"src1", true},
		".carapace-db-work-123.db":                  {"", false},
		"notes.txt":                                 {"", false},
	}
	for name, expect := range cases {
		base, ok := parseCacheName(name)
		if ok != expect.ok {
			t.Errorf("%s: expected ok=%v, got %v", name, expect.ok, ok)
			continue
		}
		if ok && base != expect.base {
			t.Errorf("%s: expected base %q, got %q", name, expect.base, base)
		}
	}
}
