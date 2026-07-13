package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	sweepMaxFileSize = 1 << 20 // skip files larger than 1 MiB
	sweepMaxMatches  = 200
)

// sweepEtc scans <root>/etc for leftover whole-word occurrences of the old
// short hostname (which also matches its FQDN forms) and returns
// "path:line: text" entries for the user to review.
func (e *engine) sweepEtc() ([]string, error) {
	matches, err := grepTree(e.path("/etc"), e.oldShort, sweepMaxMatches)
	if err != nil {
		return nil, err
	}
	// In dry-run nothing was written yet, so drop files the tool would fix —
	// the report should show what would remain AFTER the change.
	skip := map[string]bool{}
	if e.dryRun {
		for _, rel := range e.changed {
			skip[rel] = true
		}
	}
	// Report paths as they appear on the target system.
	out := matches[:0]
	for _, m := range matches {
		if i := strings.IndexByte(m, ':'); i > 0 {
			if rel, rerr := filepath.Rel(e.root, m[:i]); rerr == nil && !strings.HasPrefix(rel, "..") {
				if skip["/"+rel] {
					continue
				}
				m = "/" + rel + m[i:]
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// grepTree walks dir and returns up to limit "path:line: text" matches of
// name as a whole word in regular text files.
func grepTree(dir, name string, limit int) ([]string, error) {
	var matches []string
	truncated := false
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if len(matches) >= limit {
			truncated = true
			return filepath.SkipAll
		}
		if d.IsDir() || d.Type() != 0 { // only regular files; no symlinks/sockets
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Size() > sweepMaxFileSize {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if isBinary(data) {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if containsWholeWord(line, name) {
				matches = append(matches, fmt.Sprintf("%s:%d: %s", p, i+1, strings.TrimSpace(line)))
				if len(matches) >= limit {
					truncated = true
					break
				}
			}
		}
		return nil
	})
	if truncated {
		matches = append(matches, fmt.Sprintf("... (stopped after %d matches)", limit))
	}
	return matches, err
}

func containsWholeWord(s, word string) bool {
	i := 0
	for {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		j += i
		before := j == 0 || !isNameChar(s[j-1])
		after := j+len(word) == len(s) || !isNameChar(s[j+len(word)])
		if before && after {
			return true
		}
		i = j + 1
	}
}

// isBinary reports whether data looks like a binary file (NUL byte in the
// first 8 KiB).
func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}
