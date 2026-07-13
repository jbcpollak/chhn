# chhn — change hostname, thoroughly

`chhn` changes the hostname of an Ubuntu (24.04/26.04) system everywhere it
lives, so the old name cannot resurface after a reboot:

- live kernel hostname (`hostnamectl set-hostname`, with a `sethostname(2)`
  fallback if hostnamectl is missing)
- `/etc/hostname`
- `/etc/hosts` (rewrites the old name and guarantees a `127.0.1.1` entry)
- `/etc/machine-info` (systemd pretty hostname)
- cloud-init: writes `/etc/cloud/cloud.cfg.d/99-chhn-preserve-hostname.cfg`
  with `preserve_hostname: true` so cloud-init doesn't revert the change on
  the next boot, and reports stale references in `/var/lib/cloud`
- well-known service configs when present: `/etc/mailname`,
  `/etc/postfix/main.cf`, `/etc/salt/minion_id`, `/etc/ssmtp/ssmtp.conf`,
  `/etc/hosts.allow`, `/etc/hosts.deny`, `/etc/dhcp/dhclient.conf`,
  netplan YAMLs, `/etc/initramfs-tools/*`, `/etc/dropbear/initramfs/*`
- `/etc/default/grub` (e.g. `ip=...:<hostname>:...` kernel args), running
  `update-grub` if it changed
- always regenerates the initramfs (`update-initramfs -u -k all`) so no old
  hostname stays baked into boot artifacts

After applying the known changes it sweeps all of `/etc` and **reports** any
remaining occurrences of the old hostname (e.g. SSH host key comments) for
manual review — it does not blind-replace files it doesn't know.

Replacements are whole-word: `oldhost` is rewritten in `oldhost.example.com`
(same machine, qualified) but never inside distinct names like
`oldhost-backup` or `myoldhost`.

## Usage

```sh
# see what would happen (safe, needs no root)
./chhn --dry-run new-name

# do it
sudo ./chhn new-name

# FQDNs work; the short name is used where appropriate
sudo ./chhn web-02.example.com

# override the detected old name
sudo ./chhn --old web-01 web-02
```

Every modified file is backed up to `/var/backups/chhn/<timestamp>/` with its
original path and permissions. A reboot afterwards is recommended to confirm
the change survives boot.

## Build

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o chhn .
```

Stdlib only; the result is a static binary you can copy to any amd64 Ubuntu
machine.

## Test

```sh
go test ./...
```

Tests run the full engine against a fake filesystem root (`--root`), where
external commands are recorded instead of executed.
