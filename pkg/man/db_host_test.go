package man

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func writeCmdSpec(t *testing.T, path, name, doc string) {
	t.Helper()
	content := fmt.Sprintf("name: %v\ndocumentation:\n  command: |\n    %v\n", name, doc)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeManCmdTree(t *testing.T, root string, hosts ...string) {
	t.Helper()
	for _, host := range hosts {
		hostDir := filepath.Join(root, "cmd", host)
		if err := os.MkdirAll(hostDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeCmdSpec(t, filepath.Join(hostDir, host+".yaml"), host, host+" docs")
	}
}

func TestCompileManDir_CompleterNamedDB(t *testing.T) {
	dir := t.TempDir()
	writeManCmdTree(t, filepath.Join(dir, "man"), "aws")

	db := filepath.Join(dir, "aws.db")
	if err := CompileManDir(filepath.Join(dir, "man"), db); err != nil {
		t.Fatalf("compile: %v", err)
	}
	if got := mustDescribe(t, db, "cmd://aws"); got == "" {
		t.Fatal("expected aws cmd docs in completer-named db")
	}
}

func TestCompileManDir_RejectsForeignHostInCompleterNamedDB(t *testing.T) {
	dir := t.TempDir()
	writeManCmdTree(t, filepath.Join(dir, "man"), "aws")

	db := filepath.Join(dir, "aws.db")
	if err := CompileManDir(filepath.Join(dir, "man"), db); err != nil {
		t.Fatalf("compile: %v", err)
	}

	writeManCmdTree(t, filepath.Join(dir, "man"), "git")
	if err := CompileManDir(filepath.Join(dir, "man"), db); err == nil {
		t.Fatal("expected foreign host to be rejected")
	}
	if got := mustDescribe(t, db, "cmd://aws"); got == "" {
		t.Fatal("existing db was truncated by rejected compile")
	}
}

func TestCompileSpec_CompleterNamedDB(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "aws.yaml")
	writeCmdSpec(t, spec, "aws", "AWS docs")

	db := filepath.Join(dir, "aws.db")
	if err := CompileSpec(spec, db); err != nil {
		t.Fatalf("compile: %v", err)
	}
	if got := mustDescribe(t, db, "cmd://aws"); got == "" {
		t.Fatal("expected aws cmd docs in completer-named db")
	}

	writeCmdSpec(t, filepath.Join(dir, "git.yaml"), "git", "Git docs")
	if err := CompileSpec(filepath.Join(dir, "git.yaml"), db); err == nil {
		t.Fatal("expected foreign host to be rejected")
	}
}

func TestCompileDB_ImportIntoCompleterNamedDB(t *testing.T) {
	dir := t.TempDir()
	writeManCmdTree(t, filepath.Join(dir, "src"), "aws")
	src := filepath.Join(dir, "cmd.db")
	if err := CompileManDir(filepath.Join(dir, "src"), src); err != nil {
		t.Fatalf("compile src: %v", err)
	}

	dst := filepath.Join(dir, "aws.db")
	if err := CompileDB(src, dst); err != nil {
		t.Fatalf("import: %v", err)
	}
	if got := mustDescribe(t, dst, "cmd://aws"); got == "" {
		t.Fatal("expected imported aws cmd docs")
	}

	writeManCmdTree(t, filepath.Join(dir, "gitman"), "git")
	gitDB := filepath.Join(dir, "gitman", "git.db")
	if err := CompileManDir(filepath.Join(dir, "gitman"), gitDB); err != nil {
		t.Fatalf("compile git: %v", err)
	}
	if err := CompileDB(gitDB, dst); err == nil {
		t.Fatal("expected foreign host import to be rejected")
	}
	if got := mustDescribe(t, dst, "cmd://aws"); got == "" {
		t.Fatal("existing db was truncated by rejected import")
	}
}

func TestIndexDBs_CmdHostDBAndCarapacePriority(t *testing.T) {
	dir := t.TempDir()

	// fallback: cmd/aws docs in the carapace db
	writeManCmdTree(t, filepath.Join(dir, "fallback"), "aws", "git")
	fallbackSrc := filepath.Join(dir, "fallback", "cmd.db")
	if err := CompileManDir(filepath.Join(dir, "fallback"), fallbackSrc); err != nil {
		t.Fatalf("compile fallback src: %v", err)
	}
	if err := CompileDB(fallbackSrc, filepath.Join(dir, "carapace.db")); err != nil {
		t.Fatalf("import fallback: %v", err)
	}

	// completer-named db with fresh docs for its own host
	writeManCmdTree(t, filepath.Join(dir, "named"), "aws")
	namedSrc := filepath.Join(dir, "named", "cmd.db")
	if err := CompileManDir(filepath.Join(dir, "named"), namedSrc); err != nil {
		t.Fatalf("compile named src: %v", err)
	}
	named := filepath.Join(dir, "aws.db")
	if err := CompileDB(namedSrc, named); err != nil {
		t.Fatalf("import named: %v", err)
	}

	index, err := indexDBs([]string{dir})
	if err != nil {
		t.Fatal(err)
	}

	if got := index[indexKey("cmd", "aws")]; got != named {
		t.Fatalf("expected cmd/aws to resolve to %s, got %q", named, got)
	}
	if got := index[indexKey("cmd", "git")]; filepath.Base(got) != "carapace.db" {
		t.Fatalf("expected cmd/git to resolve to the carapace fallback, got %q", got)
	}
}

func TestLookupDB_PrefersCompleterNamedDBAndSkipsUnrelated(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_DIRS", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))

	manDir := filepath.Join(root, "config", "carapace", "man")
	if err := os.MkdirAll(manDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// completer-named db providing cmd/zzz
	zzzDir := filepath.Join(root, "tree1", "cmd", "zzz")
	if err := os.MkdirAll(zzzDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCmdSpec(t, filepath.Join(zzzDir, "zzz.yaml"), "zzz", "zzz named docs")
	if err := CompileManDir(filepath.Join(root, "tree1"), filepath.Join(manDir, "zzz.db.zst")); err != nil {
		t.Fatalf("compile zzz: %v", err)
	}

	// fallback db with a different doc for cmd/zzz plus an unrelated host
	fallbackDir := filepath.Join(root, "tree2", "cmd")
	for _, host := range []string{"zzz", "aws"} {
		hostDir := filepath.Join(fallbackDir, host)
		if err := os.MkdirAll(hostDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeCmdSpec(t, filepath.Join(hostDir, host+".yaml"), host, host+" fallback docs")
	}
	if err := CompileManDir(filepath.Join(root, "tree2"), filepath.Join(manDir, "carapace.db.zst")); err != nil {
		t.Fatalf("compile carapace: %v", err)
	}

	var doc string
	found, err := lookupDB("cmd", "zzz", func(bucket *bolt.Bucket) error {
		doc = string(bucket.Get([]byte("command")))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected cmd/zzz to be found")
	}
	if !strings.Contains(doc, "zzz named docs") {
		t.Fatalf("expected completer-named db to win, got %q", doc)
	}

	// only the probed target may have been decompressed
	cacheDir := filepath.Join(root, "cache", "carapace", "man")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "carapace.") {
			t.Fatalf("unrelated carapace db was decompressed: %s", entry.Name())
		}
	}
}
