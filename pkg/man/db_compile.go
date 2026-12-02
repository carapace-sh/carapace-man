package man

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/carapace-sh/carapace/pkg/command"
	bolt "go.etcd.io/bbolt"
	"go.yaml.in/yaml/v3"
)

type compileOptions struct {
	amend bool
}

// CompileOption customizes compilation.
type CompileOption func(*compileOptions)

// WithAmend updates an existing database instead of rebuilding it from
// scratch: processed host buckets are replaced, others are preserved.
func WithAmend(amend bool) CompileOption {
	return func(o *compileOptions) { o.amend = amend }
}

func newCompileOptions(opts []CompileOption) compileOptions {
	var o compileOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// bulkFillPercent packs b-tree pages fully during bulk writes; bbolt's
// default of 0.5 leaves pages half empty to amortize future inserts, but
// documentation databases are written once and never grow afterwards.
const bulkFillPercent = 1.0

const commandSchemaURL = "https://carapace.sh/schemas/command.json"

var commandKeys = []string{
	"name", "aliases", "parsing", "flags", "persistentflags",
	"exclusiveflags", "run", "completion", "commands", "documentation", "examples",
}

func hasCommandSchemaHeader(content []byte) bool {
	return strings.Contains(string(content), "yaml-language-server: $schema="+commandSchemaURL)
}

// looksLikeCommand reports whether top-level keys of the YAML document
// resemble a carapace-spec command (headerless fallback).
func looksLikeCommand(content []byte) (bool, error) {
	var m map[string]yaml.Node
	if err := yaml.Unmarshal(content, &m); err != nil {
		return false, err
	}
	for _, key := range commandKeys {
		if _, ok := m[key]; ok {
			return true, nil
		}
	}
	return false, nil
}

// CompileSpec compiles a carapace-spec command spec into a bbolt DB.
// The host is derived from the spec's root command name (first word).
// If the spec has no name, host is derived from the filename (without .yaml).
// A spec is recognized as a command by its schema header or command-like
// content; generic scheme docs must be compiled as part of a man directory
// tree (CompileManDir) instead.
func CompileSpec(specPath, dbPath string, opts ...CompileOption) error {
	content, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	o := newCompileOptions(opts)
	isCommand := hasCommandSchemaHeader(content)
	if !isCommand {
		isCommand, err = looksLikeCommand(content)
		if err != nil {
			return err
		}
	}
	if !isCommand {
		return fmt.Errorf("%v: not a command spec (missing %v schema header); generic scheme docs must be compiled within their man directory tree", specPath, commandSchemaURL)
	}
	var cmd command.Command
	if err := yaml.Unmarshal(content, &cmd); err != nil {
		return err
	}
	host, _, _ := strings.Cut(cmd.Name, " ")
	if host == "" {
		host = strings.TrimSuffix(filepath.Base(specPath), ".yaml")
	}
	if err := validateCompileDBHost(dbPath, "cmd", host); err != nil {
		return err
	}
	return compileCmd(cmd, host, dbPath, o)
}

// CompileSpecReader compiles a spec from a reader (e.g. stdin) into a bbolt DB.
// If host is empty, it's derived from the spec's root command name.
func CompileSpecReader(r io.Reader, host, dbPath string, opts ...CompileOption) error {
	content, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	o := newCompileOptions(opts)
	var cmd command.Command
	if err := yaml.Unmarshal(content, &cmd); err != nil {
		return err
	}
	if host == "" {
		host, _, _ = strings.Cut(cmd.Name, " ")
	}
	if err := validateCompileDBHost(dbPath, "cmd", host); err != nil {
		return err
	}
	return compileCmd(cmd, host, dbPath, o)
}

func dbBaseName(dbPath string) string {
	return strings.TrimSuffix(strings.TrimSuffix(filepath.Base(dbPath), ".zst"), ".db")
}

// validateCompileDBHost enforces that a database only contains documentation
// matching its base name. The special "carapace" name may contain any scheme,
// the aggregate "cmd" name any host of the cmd scheme, and a completer-named
// database (e.g. aws.db.zst) the cmd documentation for its own host; any other
// database only the scheme matching its base name.
func validateCompileDBHost(dbPath, scheme, host string) error {
	base := dbBaseName(dbPath)
	switch {
	case base == "carapace":
		return nil
	case scheme == "cmd":
		if base == "cmd" || base == host {
			return nil
		}
		return fmt.Errorf("db %q may only contain cmd documentation for host %q (not %q)", filepath.Base(dbPath), base, host)
	case base != scheme:
		return fmt.Errorf("db %q may only contain scheme %q", filepath.Base(dbPath), base)
	}
	return nil
}

// CompileHostDir compiles all *.yaml split spec files in a directory into a
// single host bucket in a bbolt DB. The host name is the directory name.
// This handles the man/cmd/<host>/ layout where each file is a partial spec
// for one subcommand (e.g. git.commit.yaml, git.log.yaml) plus the root
// (git.yaml). The path prefix for each file is derived from the filename
// (the part after <host>. with dots replaced by slashes), or from the spec's
// name field if present.
func CompileHostDir(hostDir, dbPath string, opts ...CompileOption) error {
	o := newCompileOptions(opts)
	if err := validateCompileDBHost(dbPath, "cmd", filepath.Base(hostDir)); err != nil {
		return err
	}
	return withWritableDB(dbPath, o.amend, func(db *bolt.DB) error {
		return compileHostDirIntoDB(db, hostDir, o)
	})
}

// CompileStatic compiles a static scheme doc (map[string]string YAML) into a bbolt DB.
// If a value starts with "./", it's resolved as a file path relative to the YAML file's directory.
func CompileStatic(yamlPath, scheme, host, dbPath string, opts ...CompileOption) error {
	o := newCompileOptions(opts)
	if err := validateCompileDBHost(dbPath, scheme, host); err != nil {
		return err
	}
	return withWritableDB(dbPath, o.amend, func(db *bolt.DB) error {
		return compileStaticFileIntoDB(db, yamlPath, scheme, host, o)
	})
}

// CompileManDir compiles an entire man/ directory tree into a single bbolt DB.
// man/cmd/<host>/*.yaml → cmd scheme, each subdirectory = one host
// man/<scheme>/<host>/<host>.yaml → static scheme, each file = one host
func CompileManDir(manDir, dbPath string, opts ...CompileOption) error {
	o := newCompileOptions(opts)
	targets, err := scanManDir(manDir)
	if err != nil {
		return err
	}
	// validate before preparing the writable DB so a rejected target never
	// truncates an existing database
	for _, target := range targets {
		if err := validateCompileDBHost(dbPath, target.scheme, target.host); err != nil {
			return err
		}
	}
	return withWritableDB(dbPath, o.amend, func(db *bolt.DB) error {
		for _, target := range targets {
			schemeDir := filepath.Join(manDir, target.scheme)
			if target.scheme == "cmd" {
				hostPath := filepath.Join(schemeDir, target.host)
				if err := compileHostDirIntoDB(db, hostPath, o); err != nil {
					return fmt.Errorf("cmd/%s: %w", target.host, err)
				}
			} else {
				yamlFile := filepath.Join(schemeDir, target.host, target.host+".yaml")
				if err := compileStaticFileIntoDB(db, yamlFile, target.scheme, target.host, o); err != nil {
					return fmt.Errorf("%s/%s: %w", target.scheme, target.host, err)
				}
			}
		}
		return nil
	})
}

type manDirTarget struct {
	scheme string
	host   string
}

// scanManDir enumerates the (scheme, host) documentation targets of a man
// directory tree: man/cmd/<host>/ for the cmd scheme and
// <scheme>/<host>/<host>.yaml for generic schemes.
func scanManDir(manDir string) ([]manDirTarget, error) {
	entries, err := os.ReadDir(manDir)
	if err != nil {
		return nil, err
	}
	var targets []manDirTarget
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		scheme := entry.Name()
		hosts, err := os.ReadDir(filepath.Join(manDir, scheme))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", scheme, err)
		}
		for _, hostDir := range hosts {
			if !hostDir.IsDir() {
				continue
			}
			if scheme != "cmd" {
				yamlFile := filepath.Join(manDir, scheme, hostDir.Name(), hostDir.Name()+".yaml")
				if _, err := os.Stat(yamlFile); err != nil {
					continue
				}
			}
			targets = append(targets, manDirTarget{scheme: scheme, host: hostDir.Name()})
		}
	}
	return targets, nil
}

// CompileDB imports all hosts from a compiled bbolt database into another.
// Source databases (.db or .db.zst) are read read-only. Imported hosts replace
// existing hosts with the same scheme and name; other hosts are preserved when
// compiling with --amend.
func CompileDB(srcDB, dstDB string, opts ...CompileOption) error {
	o := newCompileOptions(opts)
	src, err := openReadDB(srcDB)
	if err != nil {
		return err
	}
	defer src.Close()

	// validate before preparing the writable DB so a rejected import never
	// truncates an existing database
	if err := src.View(func(srcTx *bolt.Tx) error {
		return srcTx.ForEach(func(schemeName []byte, srcScheme *bolt.Bucket) error {
			return srcScheme.ForEachBucket(func(hostName []byte) error {
				return validateCompileDBHost(dstDB, string(schemeName), string(hostName))
			})
		})
	}); err != nil {
		return err
	}

	return withWritableDB(dstDB, o.amend, func(dst *bolt.DB) error {
		return dst.Update(func(dstTx *bolt.Tx) error {
			return src.View(func(srcTx *bolt.Tx) error {
				return srcTx.ForEach(func(schemeName []byte, srcScheme *bolt.Bucket) error {
					dstScheme, err := dstTx.CreateBucketIfNotExists(schemeName)
					if err != nil {
						return err
					}
					return srcScheme.ForEachBucket(func(hostName []byte) error {
						dstHost, err := createHostBucket(dstScheme, string(hostName), o)
						if err != nil {
							return err
						}
						srcHost := srcScheme.Bucket(hostName)
						if srcHost == nil {
							return nil
						}
						return srcHost.ForEach(func(k, v []byte) error {
							if v == nil {
								return nil
							}
							return dstHost.Put(k, v)
						})
					})
				})
			})
		})
	})
}

func compileHostDirIntoDB(db *bolt.DB, hostDir string, o compileOptions) error {
	host := filepath.Base(hostDir)
	entries, err := os.ReadDir(hostDir)
	if err != nil {
		return err
	}
	return db.Update(func(tx *bolt.Tx) error {
		schemeBucket, err := tx.CreateBucketIfNotExists([]byte("cmd"))
		if err != nil {
			return err
		}
		hostBucket, err := createHostBucket(schemeBucket, host, o)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
				continue
			}
			specPath := filepath.Join(hostDir, entry.Name())
			content, err := os.ReadFile(specPath)
			if err != nil {
				return err
			}
			var cmd command.Command
			if err := yaml.Unmarshal(content, &cmd); err != nil {
				fmt.Fprintf(os.Stderr, "warning: skipping %s: %v\n", entry.Name(), err)
				continue
			}
			filename := UnmangleFilename(strings.TrimSuffix(entry.Name(), ".yaml"))
			var prefix string
			if filename != host {
				remaining := strings.TrimPrefix(filename, host+".")
				prefix = strings.ReplaceAll(remaining, ".", "/")
			}
			if cmd.Name != "" {
				nameParts := strings.Fields(cmd.Name)
				if len(nameParts) > 0 && nameParts[0] == host {
					if len(nameParts) > 1 {
						prefix = strings.Join(nameParts[1:], "/")
					} else {
						prefix = ""
					}
				}
			}
			if err := writeCmdDocs(hostBucket, cmd, prefix); err != nil {
				return fmt.Errorf("%s: %w", entry.Name(), err)
			}
		}
		return nil
	})
}

func compileStaticFileIntoDB(db *bolt.DB, yamlPath, scheme, host string, o compileOptions) error {
	content, err := os.ReadFile(yamlPath)
	if err != nil {
		return err
	}
	var m map[string]string
	if err := yaml.Unmarshal(content, &m); err != nil {
		return err
	}
	baseDir := filepath.Dir(yamlPath)
	return db.Update(func(tx *bolt.Tx) error {
		schemeBucket, err := tx.CreateBucketIfNotExists([]byte(scheme))
		if err != nil {
			return err
		}
		hostBucket, err := createHostBucket(schemeBucket, host, o)
		if err != nil {
			return err
		}
		for key, value := range m {
			if value == "" {
				continue
			}
			if suffix, ok := strings.CutPrefix(value, "./"); ok {
				resolved := filepath.Join(baseDir, suffix)
				content, err := os.ReadFile(resolved)
				if err != nil {
					return fmt.Errorf("resolve %s: %w", value, err)
				}
				if err := hostBucket.Put([]byte(key), content); err != nil {
					return err
				}
			} else {
				if err := hostBucket.Put([]byte(key), []byte(value)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func compileCmd(cmd command.Command, host, dbPath string, o compileOptions) error {
	return withWritableDB(dbPath, o.amend, func(db *bolt.DB) error {
		return db.Update(func(tx *bolt.Tx) error {
			schemeBucket, err := tx.CreateBucketIfNotExists([]byte("cmd"))
			if err != nil {
				return err
			}
			hostBucket, err := createHostBucket(schemeBucket, host, o)
			if err != nil {
				return err
			}
			return writeCmdDocs(hostBucket, cmd, "")
		})
	})
}

// createHostBucket replaces the given host bucket so that a recompiled host
// starts without stale entries; other hosts are left untouched.
func createHostBucket(schemeBucket *bolt.Bucket, host string, o compileOptions) (*bolt.Bucket, error) {
	if o.amend {
		if previous := schemeBucket.Bucket([]byte(host)); previous != nil {
			if err := schemeBucket.DeleteBucket([]byte(host)); err != nil {
				return nil, err
			}
		}
	}
	hostBucket, err := schemeBucket.CreateBucketIfNotExists([]byte(host))
	if err != nil {
		return nil, err
	}
	hostBucket.FillPercent = bulkFillPercent
	return hostBucket, nil
}

func writeCmdDocs(bucket *bolt.Bucket, cmd command.Command, prefix string) error {
	for _, sub := range cmd.Commands {
		subPrefix := prefix
		if subPrefix != "" {
			subPrefix += "/"
		}
		subPrefix += strings.SplitN(sub.Name, " ", 2)[0]
		if err := writeCmdDocs(bucket, sub, subPrefix); err != nil {
			return err
		}
	}

	keyPrefix := prefix
	if keyPrefix != "" {
		keyPrefix += "/"
	}

	if cmd.Documentation.Command != "" {
		if err := bucket.Put([]byte(keyPrefix+"command"), []byte(cmd.Documentation.Command)); err != nil {
			return err
		}
	}
	for flag, doc := range cmd.Documentation.Flag {
		if doc != "" {
			if err := bucket.Put([]byte(keyPrefix+"flag/"+flag), []byte(doc)); err != nil {
				return err
			}
		}
	}
	for i, doc := range cmd.Documentation.Positional {
		if doc != "" {
			if err := bucket.Put([]byte(keyPrefix+fmt.Sprintf("positional/%d", i)), []byte(doc)); err != nil {
				return err
			}
		}
	}
	if cmd.Documentation.PositionalAny != "" {
		if err := bucket.Put([]byte(keyPrefix+"positionalany"), []byte(cmd.Documentation.PositionalAny)); err != nil {
			return err
		}
	}
	for i, doc := range cmd.Documentation.Dash {
		if doc != "" {
			if err := bucket.Put([]byte(keyPrefix+fmt.Sprintf("dash/%d", i)), []byte(doc)); err != nil {
				return err
			}
		}
	}
	if cmd.Documentation.DashAny != "" {
		if err := bucket.Put([]byte(keyPrefix+"dashany"), []byte(cmd.Documentation.DashAny)); err != nil {
			return err
		}
	}
	for name, doc := range cmd.Examples {
		if doc != "" {
			if err := bucket.Put([]byte(keyPrefix+"example/"+name), []byte(doc)); err != nil {
				return err
			}
		}
	}
	return nil
}

func compileStaticMap(m map[string]string, scheme, host, dbPath, baseDir string, o compileOptions) error {
	return withWritableDB(dbPath, o.amend, func(db *bolt.DB) error {
		return db.Update(func(tx *bolt.Tx) error {
			schemeBucket, err := tx.CreateBucketIfNotExists([]byte(scheme))
			if err != nil {
				return err
			}
			hostBucket, err := createHostBucket(schemeBucket, host, o)
			if err != nil {
				return err
			}
			for key, value := range m {
				if value == "" {
					continue
				}
				if suffix, ok := strings.CutPrefix(value, "./"); ok {
					resolved := filepath.Join(baseDir, suffix)
					content, err := os.ReadFile(resolved)
					if err != nil {
						return fmt.Errorf("resolve %s: %w", value, err)
					}
					if err := hostBucket.Put([]byte(key), content); err != nil {
						return err
					}
				} else {
					if err := hostBucket.Put([]byte(key), []byte(value)); err != nil {
						return err
					}
				}
			}
			return nil
		})
	})
}
