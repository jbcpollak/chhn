package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

type engine struct {
	root     string // filesystem root, "/" for the real system
	dryRun   bool
	oldFull  string
	oldShort string
	newFull  string
	newShort string

	backupDir string // relative to root, e.g. var/backups/chhn/1720900000
	out       io.Writer

	changed  []string // files modified (or that would be, in dry-run)
	commands []string // external commands run (or printed)
	notes    []string // warnings and follow-ups for the user
}

// live reports whether we are actually mutating the running system.
func (e *engine) live() bool { return e.root == "/" && !e.dryRun }

// path maps an absolute system path like /etc/hosts onto the working root.
func (e *engine) path(rel string) string {
	return filepath.Join(e.root, strings.TrimPrefix(rel, "/"))
}

func (e *engine) notef(format string, args ...any) {
	e.notes = append(e.notes, fmt.Sprintf(format, args...))
}

func (e *engine) run() error {
	mode := "apply"
	if e.dryRun {
		mode = "dry-run"
	}
	fmt.Fprintf(e.out, "chhn: %s -> %s (root=%s, mode=%s)\n\n", e.oldFull, e.newFull, e.root, mode)

	if err := e.setHostname(); err != nil {
		return err
	}
	if err := e.updateHosts(); err != nil {
		return err
	}
	if err := e.updateCloudInit(); err != nil {
		return err
	}
	if err := e.updateServiceFiles(); err != nil {
		return err
	}
	if err := e.updateGrub(); err != nil {
		return err
	}
	e.regenInitramfs()

	matches, err := e.sweepEtc()
	if err != nil {
		e.notef("sweep of /etc failed: %v", err)
	}
	e.postCheck()
	e.printSummary(matches)
	return nil
}

// runCmd executes an external command on the live system; otherwise it only
// records what would run.
func (e *engine) runCmd(name string, args ...string) {
	cmdline := strings.TrimSpace(name + " " + strings.Join(args, " "))
	if !e.live() {
		e.commands = append(e.commands, cmdline+" (not executed)")
		return
	}
	if _, err := exec.LookPath(name); err != nil {
		e.notef("%s not found in PATH; run manually: %s", name, cmdline)
		return
	}
	fmt.Fprintf(e.out, "  running %s\n", cmdline)
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		e.notef("command failed: %s: %v\n%s", cmdline, err, strings.TrimSpace(string(out)))
		return
	}
	e.commands = append(e.commands, cmdline)
}

// backup copies the file at system path rel into the backup tree, preserving
// its relative path.
func (e *engine) backup(rel string) error {
	src := e.path(rel)
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	dst := filepath.Join(e.root, e.backupDir, strings.TrimPrefix(rel, "/"))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, fi.Mode().Perm())
}

// writeFileContent sets the file at system path rel to content, backing up
// any existing version. It is a no-op when the content is already identical.
func (e *engine) writeFileContent(rel, content string) error {
	abs := e.path(rel)
	oldData, readErr := os.ReadFile(abs)
	exists := readErr == nil
	if exists && string(oldData) == content {
		return nil
	}

	e.changed = append(e.changed, rel)
	if e.dryRun {
		printDiff(e.out, rel, string(oldData), content)
		return nil
	}
	fmt.Fprintf(e.out, "  updating %s\n", rel)

	mode := os.FileMode(0o644)
	if exists {
		if err := e.backup(rel); err != nil {
			return fmt.Errorf("backing up %s: %w", rel, err)
		}
		if fi, err := os.Stat(abs); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".chhn-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), abs)
}

// editFile applies transform to an existing file; missing files are skipped.
func (e *engine) editFile(rel string, transform func(string) (string, int)) error {
	data, err := os.ReadFile(e.path(rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		e.notef("cannot read %s: %v", rel, err)
		return nil
	}
	newContent, n := transform(string(data))
	if n == 0 || newContent == string(data) {
		return nil
	}
	return e.writeFileContent(rel, newContent)
}

// setHostname updates /etc/hostname and the live kernel hostname.
func (e *engine) setHostname() error {
	if err := e.writeFileContent("/etc/hostname", e.newFull+"\n"); err != nil {
		return err
	}
	if !e.live() {
		e.commands = append(e.commands, "hostnamectl set-hostname "+e.newFull+" (not executed)")
		return nil
	}
	if _, err := exec.LookPath("hostnamectl"); err == nil {
		e.runCmd("hostnamectl", "set-hostname", e.newFull)
		return nil
	}
	if err := syscall.Sethostname([]byte(e.newFull)); err != nil {
		return fmt.Errorf("sethostname: %w", err)
	}
	e.commands = append(e.commands, "sethostname(2) syscall (hostnamectl not found)")
	return nil
}

// updateHosts rewrites /etc/hosts and guarantees a 127.0.1.1 entry, which is
// how Debian/Ubuntu make the local hostname resolvable.
func (e *engine) updateHosts() error {
	return e.editFile("/etc/hosts", func(s string) (string, int) {
		s, n := e.applyReplacements(s)

		lines := strings.Split(s, "\n")
		has1271 := false
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) > 0 && fields[0] == "127.0.1.1" {
				has1271 = true
				break
			}
		}
		if !has1271 {
			entry := "127.0.1.1\t" + e.newFull
			if e.newShort != e.newFull {
				entry += " " + e.newShort
			}
			inserted := false
			for i, line := range lines {
				fields := strings.Fields(line)
				if len(fields) > 0 && fields[0] == "127.0.0.1" {
					lines = append(lines[:i+1], append([]string{entry}, lines[i+1:]...)...)
					inserted = true
					break
				}
			}
			if !inserted {
				lines = append([]string{entry}, lines...)
			}
			s = strings.Join(lines, "\n")
			n++
		}
		return s, n
	})
}

// updateCloudInit stops cloud-init from reverting the hostname on the next
// boot and reports stale references in its instance state.
func (e *engine) updateCloudInit() error {
	if fi, err := os.Stat(e.path("/etc/cloud")); err != nil || !fi.IsDir() {
		return nil
	}
	cfg := "# Written by chhn: keep cloud-init from resetting the hostname on boot.\npreserve_hostname: true\n"
	if err := e.writeFileContent("/etc/cloud/cloud.cfg.d/99-chhn-preserve-hostname.cfg", cfg); err != nil {
		return err
	}

	// cloud-init's cached instance data may still carry the old name; it is
	// regenerated state, so only report it.
	stateDir := e.path("/var/lib/cloud")
	if _, err := os.Stat(stateDir); err == nil {
		matches, err := grepTree(stateDir, e.oldShort, 20)
		if err == nil && len(matches) > 0 {
			e.notef("cloud-init state under /var/lib/cloud still references %q in %d file(s); it is regenerated on boot, but you can clear it with 'cloud-init clean' if desired", e.oldShort, len(matches))
		}
	}
	return nil
}

// updateServiceFiles rewrites well-known configs that commonly embed the
// hostname. Missing files are skipped.
func (e *engine) updateServiceFiles() error {
	files := []string{
		"/etc/machine-info",
		"/etc/mailname",
		"/etc/postfix/main.cf",
		"/etc/salt/minion_id",
		"/etc/ssmtp/ssmtp.conf",
		"/etc/hosts.allow",
		"/etc/hosts.deny",
		"/etc/dhcp/dhclient.conf",
	}
	for _, pattern := range []string{"/etc/netplan/*.yaml", "/etc/netplan/*.yml", "/etc/dropbear/initramfs/*"} {
		abs, err := filepath.Glob(e.path(pattern))
		if err != nil {
			continue
		}
		for _, a := range abs {
			if rel, err := filepath.Rel(e.root, a); err == nil {
				files = append(files, "/"+rel)
			}
		}
	}
	// initramfs-tools configs get baked into the initrd; fix them before
	// regeneration.
	filepath.WalkDir(e.path("/etc/initramfs-tools"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, rerr := filepath.Rel(e.root, p); rerr == nil {
			files = append(files, "/"+rel)
		}
		return nil
	})

	for _, rel := range files {
		if fi, err := os.Stat(e.path(rel)); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if err := e.editFile(rel, e.applyReplacements); err != nil {
			return err
		}
	}
	return nil
}

// updateGrub rewrites /etc/default/grub (e.g. ip=...:<hostname>: kernel
// arguments) and regenerates the GRUB config if anything changed.
func (e *engine) updateGrub() error {
	before := len(e.changed)
	if err := e.editFile("/etc/default/grub", e.applyReplacements); err != nil {
		return err
	}
	if len(e.changed) > before {
		e.runCmd("update-grub")
	}
	return nil
}

// regenInitramfs always rebuilds the initramfs so any hostname baked into
// boot artifacts is regenerated from the updated files.
func (e *engine) regenInitramfs() {
	e.runCmd("update-initramfs", "-u", "-k", "all")
}

// postCheck verifies the kernel picked up the new name on a live run.
func (e *engine) postCheck() {
	if !e.live() {
		return
	}
	b, err := os.ReadFile("/proc/sys/kernel/hostname")
	if err != nil {
		return
	}
	got := strings.TrimSpace(string(b))
	if got != e.newFull {
		e.notef("kernel hostname is %q, expected %q — check hostnamectl output", got, e.newFull)
	}
}

func (e *engine) printSummary(sweepMatches []string) {
	fmt.Fprintf(e.out, "\n== summary ==\n")

	verb := "changed"
	if e.dryRun {
		verb = "would change"
	}
	if len(e.changed) == 0 {
		fmt.Fprintf(e.out, "files %s: none\n", verb)
	} else {
		fmt.Fprintf(e.out, "files %s:\n", verb)
		for _, f := range e.changed {
			fmt.Fprintf(e.out, "  %s\n", f)
		}
	}

	if len(e.commands) > 0 {
		fmt.Fprintf(e.out, "commands:\n")
		for _, c := range e.commands {
			fmt.Fprintf(e.out, "  %s\n", c)
		}
	}

	if !e.dryRun && len(e.changed) > 0 {
		fmt.Fprintf(e.out, "backups: %s\n", filepath.Join(e.root, e.backupDir))
	}

	if len(sweepMatches) > 0 {
		fmt.Fprintf(e.out, "\nremaining occurrences of %q under /etc (review manually):\n", e.oldShort)
		for _, m := range sweepMatches {
			fmt.Fprintf(e.out, "  %s\n", m)
		}
	} else {
		fmt.Fprintf(e.out, "\nno remaining occurrences of %q found under /etc\n", e.oldShort)
	}

	if len(e.notes) > 0 {
		fmt.Fprintf(e.out, "\nnotes:\n")
		for _, n := range e.notes {
			fmt.Fprintf(e.out, "  - %s\n", n)
		}
	}

	if e.live() {
		fmt.Fprintf(e.out, "\nreboot recommended to confirm the new hostname survives boot.\n")
	}
}
