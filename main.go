// chhn thoroughly changes the hostname of an Ubuntu system: the live kernel
// hostname, /etc/hostname, /etc/hosts, systemd machine-info, cloud-init,
// well-known service configs, GRUB, and the initramfs. After applying the
// known changes it sweeps /etc and reports any remaining occurrences of the
// old hostname for manual review.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	dryRun := flag.Bool("dry-run", false, "show every change and command without touching anything")
	oldFlag := flag.String("old", "", "old hostname to replace (default: detected from /etc/hostname or the kernel)")
	rootFlag := flag.String("root", "/", "filesystem root to operate on; when not /, external commands are printed instead of executed")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: chhn [--dry-run] [--old <name>] [--root <dir>] <new-hostname>\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	newName := flag.Arg(0)
	if err := validateHostname(newName); err != nil {
		fatalf("invalid new hostname %q: %v", newName, err)
	}

	root := filepath.Clean(*rootFlag)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		fatalf("--root %q is not a directory", root)
	}

	oldName := *oldFlag
	if oldName == "" {
		var err error
		oldName, err = detectOldHostname(root)
		if err != nil {
			fatalf("%v (use --old to specify it)", err)
		}
	}
	if oldName == newName {
		fatalf("new hostname %q is the same as the old one", newName)
	}

	live := root == "/" && !*dryRun
	if live && os.Geteuid() != 0 {
		fatalf("must run as root to change the system hostname (or use --dry-run)")
	}

	e := &engine{
		root:      root,
		dryRun:    *dryRun,
		oldFull:   oldName,
		oldShort:  shortName(oldName),
		newFull:   newName,
		newShort:  shortName(newName),
		backupDir: filepath.Join("var/backups/chhn", fmt.Sprintf("%d", time.Now().Unix())),
		out:       os.Stdout,
	}
	if err := e.run(); err != nil {
		fatalf("%v", err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "chhn: "+format+"\n", args...)
	os.Exit(1)
}

// detectOldHostname reads the static hostname from <root>/etc/hostname,
// falling back to the kernel hostname when operating on the real root.
func detectOldHostname(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "etc/hostname"))
	if err == nil {
		if name := strings.TrimSpace(string(b)); name != "" {
			return name, nil
		}
	}
	if root == "/" {
		if name, herr := os.Hostname(); herr == nil && name != "" {
			return name, nil
		}
	}
	return "", fmt.Errorf("cannot detect the old hostname from %s", filepath.Join(root, "etc/hostname"))
}

// validateHostname checks RFC 1123 rules; a FQDN is accepted.
func validateHostname(name string) error {
	if len(name) == 0 || len(name) > 253 {
		return fmt.Errorf("must be 1-253 characters")
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("each dot-separated label must be 1-63 characters")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			ok := c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			if !ok {
				return fmt.Errorf("label %q contains invalid character %q", label, c)
			}
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("label %q must not start or end with a hyphen", label)
		}
	}
	return nil
}

// shortName returns the first label of a possibly fully-qualified name.
func shortName(name string) string {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[:i]
	}
	return name
}

// isNameChar reports whether b can be part of a hostname token. A dot is
// deliberately excluded so that a short name still matches as the first
// label of a FQDN.
func isNameChar(b byte) bool {
	return b == '-' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// replaceWholeWord replaces occurrences of old that are not embedded inside a
// larger hostname-like token, returning the result and the replacement count.
func replaceWholeWord(s, old, new string) (string, int) {
	var b strings.Builder
	count := 0
	i := 0
	for {
		j := strings.Index(s[i:], old)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		before := j == 0 || !isNameChar(s[j-1])
		after := j+len(old) == len(s) || !isNameChar(s[j+len(old)])
		if before && after {
			b.WriteString(s[i:j])
			b.WriteString(new)
			i = j + len(old)
			count++
		} else {
			b.WriteString(s[i : j+1])
			i = j + 1
		}
	}
	return b.String(), count
}

// applyReplacements substitutes the old hostname (both its full and short
// forms) with the corresponding new form.
func (e *engine) applyReplacements(s string) (string, int) {
	s, n1 := replaceWholeWord(s, e.oldFull, e.newFull)
	n2 := 0
	if e.oldShort != e.oldFull {
		s, n2 = replaceWholeWord(s, e.oldShort, e.newShort)
	}
	return s, n1 + n2
}

// diffLines returns "-"/"+" prefixed lines describing how to get from a to b.
func diffLines(a, b []string) []string {
	n, m := len(a), len(b)
	if n*m > 1_000_000 {
		return []string{fmt.Sprintf("(diff too large to display: %d -> %d lines)", n, m)}
	}
	// Longest common subsequence table.
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, "- "+a[i])
			i++
		default:
			out = append(out, "+ "+b[j])
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, "- "+a[i])
	}
	for ; j < m; j++ {
		out = append(out, "+ "+b[j])
	}
	return out
}

func printDiff(w io.Writer, path, oldContent, newContent string) {
	fmt.Fprintf(w, "  --- %s\n", path)
	for _, line := range diffLines(strings.Split(oldContent, "\n"), strings.Split(newContent, "\n")) {
		fmt.Fprintf(w, "  %s\n", line)
	}
}
