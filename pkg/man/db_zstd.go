package man

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/carapace-sh/carapace/pkg/xdg"
	"github.com/klauspost/compress/zstd"
	bolt "go.etcd.io/bbolt"
)

func isZstdDB(path string) bool {
	return strings.HasSuffix(path, ".db.zst")
}

// IsDBFile reports whether a path is a supported database file (.db or .db.zst).
func IsDBFile(name string) bool {
	return strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".db.zst")
}

func dbCacheDirs() []string {
	dirs := make([]string, 0, 3)
	if dir := os.Getenv("XDG_CACHE_HOME"); dir != "" {
		dirs = append(dirs, filepath.Join(dir, "carapace", "man"))
	} else if cacheDir, err := xdg.UserCacheDir(); err == nil {
		dirs = append(dirs, filepath.Join(cacheDir, "carapace", "man"))
	}
	if tmp := os.TempDir(); tmp != "" {
		dirs = append(dirs, filepath.Join(tmp, fmt.Sprintf("carapace-man-%d", os.Getuid())))
	}
	return dirs
}

// cachePrefix returns the cache directory candidates and filename prefix for a
// source DB. Cache entries are keyed by source path and basename so databases
// with the same name from different locations do not collide. Freshness is
// derived from the source file's mtime and size (hashed), so
// timestamp-preserving replacements with identical mtime and size may reuse a
// stale cached copy.
func cachePrefix(src string) ([]string, string, error) {
	cacheDirs := dbCacheDirs()
	if len(cacheDirs) == 0 {
		return nil, "", fmt.Errorf("no cache directory available")
	}
	abs, err := filepath.Abs(src)
	if err != nil {
		abs = src
	}
	base := strings.TrimSuffix(filepath.Base(src), ".db.zst")
	base = strings.TrimSuffix(base, ".zst")
	sum := sha1.Sum([]byte(filepath.ToSlash(abs)))
	prefix := base + "." + hex.EncodeToString(sum[:8]) + "."
	return cacheDirs, prefix, nil
}

// Cache retention limits. Entries older than cacheMaxAge are removed, and the
// total cache size is capped at cacheMaxSize by removing least recently used
// entries. Both can be overridden through CARAPACE_MAN_CACHE_MAX_AGE
// (duration, e.g. "48h") and CARAPACE_MAN_CACHE_MAX_SIZE (bytes).
var (
	cacheMaxAge  = 7 * 24 * time.Hour
	cacheMaxSize = int64(512 << 20)
)

func init() {
	if v := os.Getenv("CARAPACE_MAN_CACHE_MAX_AGE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cacheMaxAge = d
		}
	}
	if v := os.Getenv("CARAPACE_MAN_CACHE_MAX_SIZE"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			cacheMaxSize = n
		}
	}
}

type cacheEntry struct {
	path    string
	base    string
	modTime time.Time
	size    int64
}

// parseCacheName splits a cache filename "<base>.<pathhash>.<freshness>.db"
// into its base name. Returns false for names that are not cache entries.
func parseCacheName(name string) (string, bool) {
	if !strings.HasSuffix(name, ".db") {
		return "", false
	}
	stem := name[:len(name)-len(".db")]
	dot1 := strings.LastIndexByte(stem, '.')
	if dot1 < 0 || !isHexHash(stem[dot1+1:]) {
		return "", false
	}
	stem2 := stem[:dot1]
	dot2 := strings.LastIndexByte(stem2, '.')
	if dot2 < 0 || !isHexHash(stem2[dot2+1:]) {
		return "", false
	}
	base := stem2[:dot2]
	if base == "" {
		return "", false
	}
	return base, true
}

func isHexHash(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// pruneCacheDirs removes stale files from every cache directory, keeping the
// given path (a freshly written or currently valid entry) regardless of age.
func pruneCacheDirs(keep string) {
	for _, dir := range dbCacheDirs() {
		pruneCacheDir(dir, keep)
	}
}

// pruneCacheDir removes leftover temporary files, cache entries older than
// cacheMaxAge, older versions of the same base name, and enforces the total
// size limit by removing the least recently used entries. Errors are ignored:
// pruning is best effort and cache entries are regenerable.
func pruneCacheDir(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	var kept []cacheEntry
	keepSize := int64(0)
	if keep != "" {
		if info, err := os.Stat(keep); err == nil {
			keepSize = info.Size()
		}
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		path := filepath.Join(dir, name)
		if path == keep {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if strings.HasPrefix(name, ".carapace-db-") {
			// leftover temporary file from an interrupted decompress
			if now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(path)
			}
			continue
		}
		base, ok := parseCacheName(name)
		if !ok {
			continue // unknown file, leave it alone
		}
		if now.Sub(info.ModTime()) > cacheMaxAge {
			_ = os.Remove(path)
			continue
		}
		kept = append(kept, cacheEntry{path: path, base: base, modTime: info.ModTime(), size: info.Size()})
	}

	// drop old versions: only the newest entry per base name is kept; the
	// kept path always wins over other entries of the same base
	keepBase, _ := parseCacheName(filepath.Base(keep))
	newest := make(map[string]cacheEntry, len(kept))
	for _, e := range kept {
		if e.base == keepBase {
			_ = os.Remove(e.path)
			continue
		}
		if n, ok := newest[e.base]; ok {
			if e.modTime.After(n.modTime) {
				_ = os.Remove(n.path)
				newest[e.base] = e
			} else {
				_ = os.Remove(e.path)
			}
		} else {
			newest[e.base] = e
		}
	}

	// enforce the total size limit, removing least recently used first
	total := keepSize
	byAge := make([]cacheEntry, 0, len(newest))
	for _, e := range newest {
		total += e.size
		byAge = append(byAge, e)
	}
	if total <= cacheMaxSize {
		return
	}
	sort.Slice(byAge, func(i, j int) bool { return byAge[i].modTime.Before(byAge[j].modTime) })
	for _, e := range byAge {
		if total <= cacheMaxSize {
			break
		}
		if err := os.Remove(e.path); err == nil {
			total -= e.size
		}
	}
}

func cacheFileName(prefix string, info fs.FileInfo) string {
	sum := sha1.Sum([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10) + "." + strconv.FormatInt(info.Size(), 10)))
	return prefix + hex.EncodeToString(sum[:8]) + ".db"
}

func findFreshCache(cacheDir, prefix string, info fs.FileInfo) (string, error) {
	want := cacheFileName(prefix, info)
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".db") {
			continue
		}
		path := filepath.Join(cacheDir, name)
		if name == filepath.Base(want) {
			return path, nil
		}
		// stale cache entry for this source
		_ = os.Remove(path)
	}
	return "", nil
}

func decompressZstdDB(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	zr, err := zstd.NewReader(in)
	if err != nil {
		return err
	}
	defer zr.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".carapace-db-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		tmp.Close()
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, zr); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

func ensureDecompressedDB(src string) (string, error) {
	info, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	cacheDirs, prefix, err := cachePrefix(src)
	if err != nil {
		return "", err
	}
	for _, cacheDir := range cacheDirs {
		if cachePath, err := findFreshCache(cacheDir, prefix, info); err == nil && cachePath != "" {
			pruneCacheDirs(cachePath)
			return cachePath, nil
		}
	}

	var lastErr error
	for _, cacheDir := range cacheDirs {
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			lastErr = err
			continue
		}
		target := filepath.Join(cacheDir, filepath.Base(cacheFileName(prefix, info)))
		if err := decompressZstdDB(src, target); err != nil {
			lastErr = err
			// another process may have created a fresh cache concurrently
			if fresh, ferr := findFreshCache(cacheDir, prefix, info); ferr == nil && fresh != "" {
				return fresh, nil
			}
			continue
		}
		pruneCacheDirs(target)
		return target, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("failed to prepare decompressed cache for %s", src)
}

// openReadDB opens a database file read-only. For .db.zst files it uses a
// decompressed cache copy since bbolt requires a seekable file.
func openReadDB(path string) (*bolt.DB, error) {
	actual := path
	if isZstdDB(path) {
		var err error
		actual, err = ensureDecompressedDB(path)
		if err != nil {
			return nil, err
		}
	}
	return bolt.Open(actual, 0o400, &bolt.Options{ReadOnly: true})
}

func compressZstdDB(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".carapace-db-zst-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		tmp.Close()
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()

	zw, err := zstd.NewWriter(tmp, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return err
	}
	if _, err := io.Copy(zw, in); err != nil {
		zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

// prepareWriteDB prepares a writable bbolt database path for compilation.
// It returns the actual path to open with bbolt and a finalize function that
// must be called after the bbolt DB is closed (noop for plain .db files).
// For .db.zst targets, compilation happens in a temporary file which is
// compressed to target on finalize. With amend on .db.zst, the existing target
// is decompressed into the working file first.
func prepareWriteDB(target string, amend bool) (workPath string, finalize func() error, err error) {
	if !isZstdDB(target) {
		if !amend {
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", nil, err
			}
		}
		return target, func() error { return nil }, nil
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".carapace-db-work-*.db")
	if err != nil {
		return "", nil, err
	}
	workPath = tmp.Name()
	tmp.Close()

	if amend {
		if _, err := os.Stat(target); err == nil {
			if err := decompressToPath(target, workPath); err != nil {
				_ = os.Remove(workPath)
				return "", nil, err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(workPath)
			return "", nil, err
		} else {
			// no existing db to amend; start fresh
			_ = os.Remove(workPath)
		}
	} else {
		_ = os.Remove(workPath)
	}

	finalize = func() error {
		defer os.Remove(workPath)
		return compressZstdDB(workPath, target)
	}
	return workPath, finalize, nil
}

// withWritableDB prepares a writable bbolt database, runs fn against it, and
// finalizes the target on success. For .db.zst targets the working file is
// removed if fn or finalization fails.
func withWritableDB(target string, amend bool, fn func(*bolt.DB) error) error {
	workPath, finalize, err := prepareWriteDB(target, amend)
	if err != nil {
		return err
	}

	db, err := bolt.Open(workPath, 0o644, nil)
	if err != nil {
		if isZstdDB(target) {
			_ = os.Remove(workPath)
		}
		return err
	}

	runErr := fn(db)
	if closeErr := db.Close(); closeErr != nil && runErr == nil {
		runErr = closeErr
	}
	if runErr != nil {
		if isZstdDB(target) {
			_ = os.Remove(workPath)
		}
		return runErr
	}
	return finalize()
}

func decompressToPath(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	zr, err := zstd.NewReader(in)
	if err != nil {
		return err
	}
	defer zr.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		out.Close()
		if !ok {
			_ = os.Remove(dst)
		}
	}()
	if _, err := io.Copy(out, zr); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}
