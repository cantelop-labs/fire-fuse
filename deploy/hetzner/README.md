# Hetzner dedicated staging deployment

This deployment targets an x86-64 Hetzner dedicated root server booted directly
into Ubuntu 24.04. Hetzner Cloud servers are not suitable because they do not
expose nested virtualization.

The installed API remains bound to `127.0.0.1:8080`. Reach it through an SSH
tunnel; do not expose it directly because fire-fuse does not implement client
authentication or TLS.

## 1. Build the Linux binaries

From the repository on a machine with Go 1.26.2 or later:

```sh
./scripts/build-linux-amd64.sh
```

This produces the orchestrator, the real-host integration test binary, and
checksums under `dist/`. Obtain matching, pinned x86-64 Firecracker and jailer
binaries from an official release and verify its published checksum before
copying them to the host.

The guest kernel must support Linux IP autoconfiguration. For the staging
qualification, the rootfs must start a TCP service such as SSH so the test can
prove the guest completed boot and is reachable.

On the Linux staging host, install `curl`, `e2fsprogs`, `squashfs-tools`, and
`systemd`, then create the pinned Firecracker CI guest fixture. The script
verifies the embedded SHA-256 hashes, injects only the selected public key,
enables SSH, and produces the ext4 image used by the installer:

```sh
sudo ./deploy/hetzner/prepare-guest.sh \
  ~/.ssh/id_ed25519.pub \
  ./artifacts
```

## 2. Order a dedicated server

Enable ordering under Robot **Administration > Settings > Web Service
Settings > Ordering**, then export Robot credentials without committing them:

```sh
export HETZNER_ROBOT_USER='...'
export HETZNER_ROBOT_PASSWORD='...'
```

Inspect the current standard catalog and exact distribution strings:

```sh
./deploy/hetzner/robot-server.sh products | jq .
```

List the SSH keys already registered with Robot and select the fingerprint that
should be installed for root access:

```sh
./deploy/hetzner/robot-server.sh keys | jq .
```

If the account has no suitable key, register a local public key:

```sh
./deploy/hetzner/robot-server.sh add-key fire-fuse-staging ~/.ssh/id_ed25519.pub | jq .
```

Prepare an order. It is a Robot API validation request until `--execute` is
present:

```sh
export HETZNER_PRODUCT_ID='EX44-1-LTD'
export HETZNER_LOCATION='FSN1'
export HETZNER_DIST='Ubuntu 24.04 LTS base'
export HETZNER_SSH_KEY_FINGERPRINT='...'
export HETZNER_ADD_IPV4=1

./deploy/hetzner/robot-server.sh order | jq .
./deploy/hetzner/robot-server.sh order --execute | jq .
./deploy/hetzner/robot-server.sh order-status TRANSACTION_ID | jq .
```

Limited products can be unavailable. Select a product ID returned by the API
rather than hard-coding an assumed offer.

## 3. Check host networking

Before choosing the microVM pool, inspect every route and locally managed
network:

```sh
ip -4 address
ip -4 route
docker network ls 2>/dev/null || true
```

The default staging pool is `172.31.0.0/16`. Override it if that range overlaps
Hetzner private networking, a VPN, Docker, or another route.

## 4. Install

Copy the repository checkout and the six artifacts to the server, then run:

```sh
sudo FIRE_FUSE_ADDRESS_POOL=172.31.0.0/16 \
  ./deploy/hetzner/install.sh \
  --fire-fuse ./dist/fire-fuse-linux-amd64 \
  --integration-test ./dist/fire-fuse-integration-linux-amd64 \
  --firecracker ./artifacts/firecracker \
  --jailer ./artifacts/jailer \
  --kernel ./artifacts/vmlinux \
  --rootfs ./artifacts/ubuntu-24.ext4
```

The installer creates a dynamic non-root jailer identity, renders the strict
host configuration, persists IPv4 forwarding, installs the shared hardened
systemd unit from `packaging/systemd`, and waits for `/readyz`. It intentionally
runs the host daemon as root because TAP creation, iptables, chown, and jailer
setup require host privileges.

Do not enable systemd `PrivateDevices` or `PrivateNetwork`; they hide `/dev/kvm`
or the host network. Staging installs the same unit described in
[`docs/systemd.md`](../../docs/systemd.md), so this run validates the packaged
host contract rather than a staging-only service definition.

## 5. Run the production-realistic suite

If the fixture starts SSH on port 22:

```sh
sudo FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT=22 fire-fuse-staging-test
```

The runner first confirms the installed service is ready, stops it to avoid two
supervisors sharing reserved host namespaces, and runs the real lifecycle,
orchestrator-crash, and Firecracker-process-crash tests. The lifecycle test also
waits for the configured TCP service on the guest IP. Finally it restarts the
installed service and requires readiness again.

The TCP probe verifies guest boot and host-to-guest routing. Separately verify
DNS and outbound HTTPS from inside the fixture (for example over its staging SSH
service); those require guest credentials and are intentionally not embedded in
the host test binary.

Inspect state after the run:

```sh
systemctl status fire-fuse --no-pager
journalctl -u fire-fuse --no-pager -n 200
ip -details link show type tun
iptables -S FORWARD
iptables -t nat -S POSTROUTING
find /var/lib/fire-fuse/runtime -mindepth 1 -maxdepth 3 -print
```

An operator should separately test a full Robot hardware reset with an active
guest. Host reboot recovery cannot be safely embedded in the local test binary.

## 6. Private API access

```sh
ssh -L 8080:127.0.0.1:8080 root@SERVER_IP
curl http://127.0.0.1:8080/readyz
```

Use the Hetzner stateless firewall to restrict SSH to approved source ranges.
The guests use private `/30` networks and outbound NAT, so they do not require
additional Hetzner public addresses. Guest DNS must be present in the rootfs.

## 7. Release the server

Query cancellation data first, then explicitly execute immediate cancellation:

```sh
./deploy/hetzner/robot-server.sh cancel SERVER_NUMBER | jq .
./deploy/hetzner/robot-server.sh cancel SERVER_NUMBER --execute | jq .
```

Immediate cancellation deletes host data. Preserve logs and test reports before
executing it. Setup fees, when present, apply again to future orders.
