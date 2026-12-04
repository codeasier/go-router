// Package repohygiene keeps credential-shaped material out of the repository.
//
// Scan walks a source tree and reports two classes of problem: files whose name
// or extension implies a credential or a private key, and text that matches a
// real credential shape. It is deliberately conservative: it looks for shapes
// that only a live credential has, so the synthetic fixture markers this
// repository uses on purpose ("fixture-", "synthetic-", "Bearer <fixture-...>")
// are not findings.
//
// The rules are a backstop, not a secret scanner: a bespoke credential format
// can still be committed by accident. The no-secrets review in
// docs/security/SECURITY-CHECKLIST.md is the human half of the control.
package repohygiene

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MaxFileBytes bounds how much of a file is inspected. Anything larger is
// treated as an artifact, not source.
const MaxFileBytes = 1 << 20

// Finding is one problem, identified by path, 1-based line and rule name.
type Finding struct {
	Path string
	Line int
	Rule string
}

func (f Finding) String() string {
	if f.Line == 0 {
		return f.Path + ": " + f.Rule
	}
	return f.Path + ":" + itoa(f.Line) + ": " + f.Rule
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type rule struct {
	name    string
	pattern *regexp.Regexp
	source  string
}

var rules = []rule{
	{"openai-style secret key", regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`), `sk-[A-Za-z0-9_-]{20,}`},
	{"aws access key id", regexp.MustCompile(`(AKIA|ASIA)[0-9A-Z]{16}`), `(AKIA|ASIA)[0-9A-Z]{16}`},
	{"github token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36}`), `gh[pousr]_[A-Za-z0-9]{36}`},
	{"github fine-grained token", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`), `github_pat_[A-Za-z0-9_]{22,}`},
	{"slack token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`), `xox[baprs]-[A-Za-z0-9-]{10,}`},
	{"google api key", regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`), `AIza[0-9A-Za-z_-]{35}`},
	{"gitlab token", regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`), `glpat-[A-Za-z0-9_-]{20,}`},
	{"npm token", regexp.MustCompile(`npm_[A-Za-z0-9]{36}`), `npm_[A-Za-z0-9]{36}`},
	{"stripe live key", regexp.MustCompile(`[sr]k_live_[A-Za-z0-9]{16,}`), `[sr]k_live_[A-Za-z0-9]{16,}`},
	{"json web token", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), `eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`},
	{"private key block", regexp.MustCompile(`-----BEGIN (RSA|EC|DSA|OPENSSH|PGP) PRIVATE KEY-----`), `-----BEGIN (RSA|EC|DSA|OPENSSH|PGP) PRIVATE KEY-----`},
	{"personal home path", regexp.MustCompile(`/(home|Users)/[A-Za-z][A-Za-z0-9._-]*/`), `/(home|Users)/[A-Za-z][A-Za-z0-9._-]*/`},
}

// forbiddenNames are file names that imply a credential, a private key or a
// local database. They are refused by name regardless of content.
var forbiddenNames = map[string]bool{
	".env": true, ".netrc": true, ".npmrc": true, ".pypirc": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	"credentials": true, "secrets.yaml": true, "secrets.yml": true, "secrets.json": true,
}

var forbiddenExtensions = map[string]bool{
	".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true,
	".sqlite": true, ".sqlite3": true, ".db": true, ".env": true,
}

// skippedDirs are never part of a source tree: version control metadata, build
// output, local state and vendored dependencies.
var skippedDirs = map[string]bool{
	".git": true, ".worktrees": true, ".omc": true, ".claude": true, ".idea": true,
	"node_modules": true, "bin": true, "dist": true, "data": true, "vendor": true,
}

// Rules returns the rule names Scan can report.
func Rules() []string {
	names := make([]string, 0, len(rules)+2)
	names = append(names, "forbidden file name")
	for _, r := range rules {
		names = append(names, r.name)
	}
	return names
}

// Scan reports every finding under root. It does not follow symlinks, skips
// directories that are not source, skips files larger than MaxFileBytes and
// skips binary content.
func Scan(root string) ([]Finding, error) {
	var findings []Finding
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		if entry.IsDir() {
			if skippedDirs[entry.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		// In a linked worktree .git is a file holding the real gitdir path.
		if entry.Name() == ".git" {
			return nil
		}
		if reason, bad := forbiddenFile(entry.Name()); bad {
			findings = append(findings, Finding{Path: rel, Rule: reason})
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() > MaxFileBytes {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if isBinary(data) {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, r := range rules {
				if r.pattern.MatchString(line) {
					findings = append(findings, Finding{Path: rel, Line: i + 1, Rule: r.name})
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return findings, nil
}

func forbiddenFile(name string) (string, bool) {
	lower := strings.ToLower(name)
	if forbiddenNames[lower] {
		return "forbidden file name", true
	}
	if forbiddenExtensions[filepath.Ext(lower)] {
		return "forbidden file name", true
	}
	if strings.HasPrefix(lower, ".env.") {
		return "forbidden file name", true
	}
	return "", false
}

func isBinary(data []byte) bool {
	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}
	for _, b := range data[:limit] {
		if b == 0 {
			return true
		}
	}
	return false
}
