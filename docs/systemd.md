# systemd installation

The packaged unit targets a modern Linux distribution with systemd 245 or
newer. It uses the filesystem layout from the
[operator runbook](operations.md):

- binary: `/usr/local/bin/fire-fuse`;
- configuration: `/etc/fire-fuse/config.json`; and
- state, images, and runtime jails: `/var/lib/fire-fuse`.

## Install

Build the Linux binary, then install it and the service definition:

```sh
go build -o fire-fuse ./cmd/fire-fuse
sudo install -m 0755 fire-fuse /usr/local/bin/fire-fuse
sudo install -d -m 0750 /etc/fire-fuse
sudo install -d -m 0750 /var/lib/fire-fuse/images
sudo install -d -m 0755 /usr/local/share/doc/fire-fuse
sudo install -m 0600 config.example.json /etc/fire-fuse/config.json
sudo install -m 0644 \
  docs/api-lifecycle.md docs/openapi.yaml docs/operations.md docs/systemd.md \
  /usr/local/share/doc/fire-fuse/
sudo install -m 0644 packaging/systemd/fire-fuse.service \
  /etc/systemd/system/fire-fuse.service
```

Install Firecracker, its matching jailer, the kernel, and rootfs images at the
absolute paths selected in `config.json`. Review the complete host and
configuration checklist in the operator runbook before starting the unit.

The unit's `ConfigurationDirectory=` and `StateDirectory=` directives also
ensure the two parent directories exist whenever the service starts. They do
not populate `config.json` or install boot artifacts.

On the target Linux host, verify the unit and activate it:

```sh
sudo systemd-analyze verify /etc/systemd/system/fire-fuse.service
sudo systemctl daemon-reload
sudo systemctl enable --now fire-fuse.service
sudo systemctl status fire-fuse.service
curl --fail http://127.0.0.1:8080/readyz
```

Follow the combined fire-fuse and child-runtime output with:

```sh
sudo journalctl -u fire-fuse.service -f
```

## Shutdown contract

`KillMode=mixed` is essential for ownership safety. systemd sends the initial
SIGTERM only to the fire-fuse main process, allowing it to drain HTTP work,
terminate Firecracker, checkpoint each released resource, and close SQLite. If
the main process has not completed within `TimeoutStopSec=2min`, systemd sends
SIGKILL to every process left in the unit cgroup. This follows the
[`KillMode=mixed` contract](https://www.freedesktop.org/software/systemd/man/latest/systemd.kill.html#KillMode=).

The configured worst-case stop window is approximately:

```text
server_shutdown + shutdown_grace + shutdown_force + cleanup + overhead
```

If configuration raises that sum near two minutes, install a drop-in with a
larger outer deadline:

```sh
sudo systemctl edit fire-fuse.service
```

```ini
[Service]
TimeoutStopSec=5min
```

Do not change `KillMode` to `control-group`: doing so sends the initial SIGTERM
to Firecracker children at the same time as fire-fuse and bypasses orderly
supervisor sequencing.

## Privilege and hardening choices

The service deliberately runs as root. Firecracker's jailer requires elevated
operations including mount namespaces, `pivot_root`, `chroot`, device-node
creation, ownership changes, and access to KVM and TUN. fire-fuse additionally
manages host TAP interfaces and iptables rules. The non-root
`jailer_uid`/`jailer_gid` remain the identity to which jailer drops Firecracker.
These operations and the upstream root boundary are described in Firecracker's
[jailer documentation](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md).

The unit narrows access where compatible with those duties:

- only `/dev/kvm`, `/dev/net/tun`, and `/dev/userfaultfd` are added to the
  closed device policy, including the `mknod` access jailer needs to recreate
  them inside a chroot;
- the host filesystem is read-only except managed state and cgroup paths;
- home directories and the host temporary directory are isolated;
- kernel tunables, modules, logs, hostname, and clock are protected;
- address families are limited to Unix, IP, IPv6, and netlink sockets.

`NoNewPrivileges` remains disabled. On the qualified Ubuntu 24.04 host,
enabling it allowed jailer to construct the chroot but made its final
UID/GID-transitioned Firecracker `exec` fail with `EPERM`. This restores normal
Linux exec semantics rather than granting a capability by itself. The
root-owned, non-writable executable hierarchy, strict trusted-path validation,
loopback API, closed device policy, jailer privilege drop, chroot, and
Firecracker seccomp boundary remain the compensating controls.

The unit intentionally does not use `PrivateUsers`, `PrivateDevices`, namespace
restrictions, read-only cgroups, or a guessed capability bounding set. Those
settings conflict with known jailer operations or require real-host evidence
before they can be considered safe. Firecracker upstream currently documents
running jailer as root and does not define a stable minimal capability set.

Run this on the target host after startup to inspect remaining exposure:

```sh
sudo systemd-analyze security fire-fuse.service
```

A high numeric exposure score is expected while root and `CAP_SYS_ADMIN` remain
necessary; do not copy suggested directives blindly without rerunning the real
KVM lifecycle and restart-recovery integration tests.

## Overrides

Use a drop-in rather than editing the installed unit. For example, changing the
loopback port requires clearing and replacing `ExecStart`:

```ini
[Service]
ExecStart=
ExecStart=/usr/local/bin/fire-fuse -config /etc/fire-fuse/config.json -listen 127.0.0.1:9090
```

After any override:

```sh
sudo systemd-analyze verify fire-fuse.service
sudo systemctl daemon-reload
sudo systemctl restart fire-fuse.service
curl --fail http://127.0.0.1:9090/readyz
```
