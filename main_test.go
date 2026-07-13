package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplaceWholeWord(t *testing.T) {
	cases := []struct {
		in, old, new, want string
		count              int
	}{
		{"oldhost", "oldhost", "newhost", "newhost", 1},
		{"127.0.1.1 oldhost.example.com oldhost", "oldhost", "newhost", "127.0.1.1 newhost.example.com newhost", 2},
		{"myoldhost oldhostx", "oldhost", "newhost", "myoldhost oldhostx", 0},
		{"oldhost-backup", "oldhost", "newhost", "oldhost-backup", 0},
		{"oldhost oldhost", "oldhost", "newhost", "newhost newhost", 2},
		{"web-01.example.com", "web-01", "web-02", "web-02.example.com", 1},
		{"myweb-01", "web-01", "web-02", "myweb-01", 0},
		{"ip=10.0.0.2::10.0.0.1:255.255.255.0:oldhost:eth0:off", "oldhost", "newhost", "ip=10.0.0.2::10.0.0.1:255.255.255.0:newhost:eth0:off", 1},
	}
	for _, c := range cases {
		got, n := replaceWholeWord(c.in, c.old, c.new)
		if got != c.want || n != c.count {
			t.Errorf("replaceWholeWord(%q, %q, %q) = %q, %d; want %q, %d", c.in, c.old, c.new, got, n, c.want, c.count)
		}
	}
}

func TestValidateHostname(t *testing.T) {
	valid := []string{"a", "web-01", "web01.example.com", "A.B-C.d1"}
	for _, h := range valid {
		if err := validateHostname(h); err != nil {
			t.Errorf("validateHostname(%q) = %v; want nil", h, err)
		}
	}
	invalid := []string{"", "-web", "web-", "web..example", "web_01", "web 01",
		strings.Repeat("a", 64), strings.Repeat("a.", 127) + strings.Repeat("b", 64)}
	for _, h := range invalid {
		if err := validateHostname(h); err == nil {
			t.Errorf("validateHostname(%q) = nil; want error", h)
		}
	}
}

// writeTree creates files under root from a map of system-path -> content.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, strings.TrimPrefix(rel, "/"))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(rel, "/")))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

func newTestEngine(root string, dryRun bool) (*engine, *bytes.Buffer) {
	out := &bytes.Buffer{}
	return &engine{
		root:      root,
		dryRun:    dryRun,
		oldFull:   "oldhost",
		oldShort:  "oldhost",
		newFull:   "newhost",
		newShort:  "newhost",
		backupDir: "var/backups/chhn/test",
		out:       out,
	}, out
}

func TestEngineFakeRoot(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"/etc/hostname":        "oldhost\n",
		"/etc/hosts":           "127.0.0.1 localhost\n127.0.1.1 oldhost.example.com oldhost\n192.168.1.5 oldhost-backup\n",
		"/etc/default/grub":    "GRUB_CMDLINE_LINUX=\"ip=10.0.0.2::10.0.0.1:255.255.255.0:oldhost:eth0:off\"\n",
		"/etc/cloud/cloud.cfg": "hostname: oldhost\n",
		"/etc/mailname":        "oldhost.example.com\n",
		"/etc/motd":            "welcome to oldhost\n",
		"/etc/someconf":        "value=myoldhostx\n",
	})

	e, out := newTestEngine(root, false)
	if err := e.run(); err != nil {
		t.Fatalf("run: %v", err)
	}

	if got := readFile(t, root, "/etc/hostname"); got != "newhost\n" {
		t.Errorf("/etc/hostname = %q", got)
	}
	hosts := readFile(t, root, "/etc/hosts")
	if !strings.Contains(hosts, "127.0.1.1 newhost.example.com newhost") {
		t.Errorf("/etc/hosts missing rewritten 127.0.1.1 line:\n%s", hosts)
	}
	if !strings.Contains(hosts, "oldhost-backup") {
		t.Errorf("/etc/hosts: distinct hostname token oldhost-backup was corrupted:\n%s", hosts)
	}
	if grub := readFile(t, root, "/etc/default/grub"); strings.Contains(grub, "oldhost") || !strings.Contains(grub, ":newhost:") {
		t.Errorf("/etc/default/grub not rewritten: %q", grub)
	}
	if mail := readFile(t, root, "/etc/mailname"); mail != "newhost.example.com\n" {
		t.Errorf("/etc/mailname = %q", mail)
	}
	if cc := readFile(t, root, "/etc/cloud/cloud.cfg.d/99-chhn-preserve-hostname.cfg"); !strings.Contains(cc, "preserve_hostname: true") {
		t.Errorf("cloud-init preserve config = %q", cc)
	}
	// Decoy with the old name embedded in a longer token must be untouched.
	if got := readFile(t, root, "/etc/someconf"); got != "value=myoldhostx\n" {
		t.Errorf("/etc/someconf was modified: %q", got)
	}

	// Commands must be recorded but not executed against a fake root.
	cmds := strings.Join(e.commands, "\n")
	for _, want := range []string{"hostnamectl set-hostname newhost (not executed)", "update-grub (not executed)", "update-initramfs -u -k all (not executed)"} {
		if !strings.Contains(cmds, want) {
			t.Errorf("commands missing %q; got:\n%s", want, cmds)
		}
	}

	// The sweep must flag /etc/motd (not auto-edited) but not the decoy.
	output := out.String()
	if !strings.Contains(output, "/etc/motd:1: welcome to oldhost") {
		t.Errorf("sweep did not report /etc/motd; output:\n%s", output)
	}
	if strings.Contains(output, "someconf") {
		t.Errorf("sweep wrongly reported embedded token in /etc/someconf; output:\n%s", output)
	}

	// Backups of modified files must exist with original content.
	if b := readFile(t, root, "/var/backups/chhn/test/etc/hostname"); b != "oldhost\n" {
		t.Errorf("backup of /etc/hostname = %q", b)
	}
	if b := readFile(t, root, "/var/backups/chhn/test/etc/hosts"); !strings.Contains(b, "oldhost.example.com") {
		t.Errorf("backup of /etc/hosts = %q", b)
	}
}

func TestHostsEntryInserted(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"/etc/hostname": "oldhost\n",
		"/etc/hosts":    "127.0.0.1 localhost\n",
	})
	e, _ := newTestEngine(root, false)
	if err := e.run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	hosts := readFile(t, root, "/etc/hosts")
	lines := strings.Split(hosts, "\n")
	if len(lines) < 2 || lines[0] != "127.0.0.1 localhost" || lines[1] != "127.0.1.1\tnewhost" {
		t.Errorf("127.0.1.1 entry not inserted after localhost line:\n%s", hosts)
	}
}

func TestDryRunTouchesNothing(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"/etc/hostname": "oldhost\n",
		"/etc/hosts":    "127.0.0.1 localhost\n127.0.1.1 oldhost\n",
		"/etc/mailname": "oldhost.example.com\n",
	}
	writeTree(t, root, files)

	e, out := newTestEngine(root, true)
	if err := e.run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	for rel, want := range files {
		if got := readFile(t, root, rel); got != want {
			t.Errorf("dry-run modified %s: %q", rel, got)
		}
	}
	if len(e.changed) == 0 {
		t.Error("dry-run reported no files to change")
	}
	if _, err := os.Stat(filepath.Join(root, "var/backups")); !os.IsNotExist(err) {
		t.Error("dry-run created backups")
	}
	if !strings.Contains(out.String(), "- 127.0.1.1 oldhost") || !strings.Contains(out.String(), "+ 127.0.1.1 newhost") {
		t.Errorf("dry-run output missing diff lines:\n%s", out.String())
	}
	// Every file containing the old name would be fixed, so the sweep must
	// report nothing left over.
	if !strings.Contains(out.String(), "no remaining occurrences") {
		t.Errorf("dry-run sweep should exclude files the tool would fix:\n%s", out.String())
	}
}

func TestDetectOldHostname(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{"/etc/hostname": "  web01.example.com\n"})
	got, err := detectOldHostname(root)
	if err != nil || got != "web01.example.com" {
		t.Errorf("detectOldHostname = %q, %v", got, err)
	}
	if _, err := detectOldHostname(t.TempDir()); err == nil {
		t.Error("detectOldHostname on empty root: want error")
	}
}
