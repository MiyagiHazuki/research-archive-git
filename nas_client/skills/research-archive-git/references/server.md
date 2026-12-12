# Persistent Linux server

Run this on the authorized Linux server. For a client task, reuse an existing
server: ask its administrator for the HTTPS origin and trusted public CA or
certificate, and use `rag skill client`. Do not launch a second daemon against
its database or volume. If authorized to inspect it, check `systemctl status ragd`
and, as an authorized admin, `ragctl status`, `ragctl doctor` and
`ragctl storage stats`. Resolve failures with its administrator.

For a fresh install use the approved host, listener, port, disk and admin access. This recipe uses systemd, a stable IPv4 address on port 8443 and a **new** private directory on an **already mounted** data disk. It leaves mount and firewall configuration alone. If the approved mount differs from `/srv/archive`, substitute the actual absolute path consistently, including in the unit. Keep the client and server clocks synchronized.

## Preflight and build

Use a trusted checkout of `https://github.com/MiyagiHazuki/research-archive-git` at the approved revision. Use non-root Bash on the target, starting in the project root. Requires Go 1.23+, GCC, CGO, GNU Make, OpenSSL, curl, Python 3, iproute2, util-linux, systemd, udev and access to Go modules or a populated module cache.

Inspect `ip -br -4 addr`, `lsblk -f` and `findmnt -M /srv/archive`. Set `IP` and `UUID` to the approved server IPv4 address and lowercase filesystem UUID. Check the mount is persistent, its parent and root are trusted, and the service account can traverse and read each directory. Stop at a mismatch; do not format a disk or appropriate an existing data directory.

```bash
set -euo pipefail
[ "$(id -u)" -ne 0 ]
test -f Makefile
test -f nas_server/deployments/ragd.service
if getent passwd ragd || getent group ragd || getent group rag-admin; then exit 1; fi
[[ $(systemctl show ragd.service -p LoadState --value) = not-found ]]
for p in /usr/local/bin/ragd /usr/local/bin/ragctl /etc/ragd \
  /etc/systemd/system/ragd.service /etc/systemd/system/ragd.service.d \
  /var/lib/ragd /run/ragd /srv/archive/rag-data; do
  test ! -e "$p"
  test ! -L "$p"
done
: "${IP:?Set the approved IPv4 address}" "${UUID:?Set the approved filesystem UUID}"
python3 -I -c 'import ipaddress,sys,uuid
ip = ipaddress.IPv4Address(sys.argv[1])
sys.exit(0 if not ip.is_unspecified and str(uuid.UUID(sys.argv[2])) == sys.argv[2] else 1)' "$IP" "$UUID"
ip -o -4 addr show | awk -v ip="$IP" 'split($4,a,"/") && a[1]==ip {ok=1} END {exit !ok}'
[[ -z $(ss -Hlnt '( sport = :8443 )') ]]
mountpoint -q /srv/archive
findmnt -rn -M /srv/archive -o TARGET,SOURCE,FSTYPE,UUID
[ "$(findmnt -rn -M /srv/archive -o UUID)" = "$UUID" ]
case "$(findmnt -rn -M /srv/archive -o FSTYPE)" in ext4|xfs|f2fs) ;; *) exit 1 ;; esac
CGO_ENABLED=1 make build
```

## Provision

After checking the displayed disk identity, continue from the same checkout and shell. Run the privileged block only through an authorized administrator. Let the operator authenticate in a terminal, never in chat. On a host without sudo, the administrator can run the inner block with the verified `IP` and `UUID` in a root shell.

```bash
sudo env IP="${IP:?}" UUID="${UUID:?}" bash -se <<'ROOT'
set -euo pipefail
umask 077
if getent passwd ragd || getent group ragd || getent group rag-admin; then exit 1; fi
for p in /usr/local/bin/ragd /usr/local/bin/ragctl /etc/ragd /etc/systemd/system/ragd.service /etc/systemd/system/ragd.service.d /var/lib/ragd /run/ragd /srv/archive/rag-data; do
  test ! -e "$p"
  test ! -L "$p"
done
mountpoint -q /srv/archive
[ "$(findmnt -rn -M /srv/archive -o UUID)" = "$UUID" ]
case "$(findmnt -rn -M /srv/archive -o FSTYPE)" in ext4|xfs|f2fs) ;; *) exit 1 ;; esac
groupadd --system ragd
groupadd --system rag-admin
useradd --system --gid ragd --no-create-home --home-dir /var/lib/ragd --shell /usr/sbin/nologin ragd
runuser -u ragd -- test -r /srv/archive
runuser -u ragd -- test -x /srv/archive
mkdir -m 0700 /srv/archive/rag-data
chown ragd:ragd /srv/archive/rag-data
VOL=$(openssl rand -hex 16)
set -C
printf '%s\n' "$VOL" > /srv/archive/rag-data/.rag-volume-v1-id
chown ragd:ragd /srv/archive/rag-data/.rag-volume-v1-id
test -d /usr/local/bin || install -d -m 0755 /usr/local/bin
install -m 0755 bin/ragd bin/ragctl /usr/local/bin/
mkdir -m 0755 /etc/ragd /etc/ragd/certs
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -subj '/CN=ragd' \
  -addext 'basicConstraints=critical,CA:FALSE' -addext 'extendedKeyUsage=serverAuth' \
  -addext "subjectAltName=IP:$IP" -keyout /etc/ragd/certs/server.key \
  -out /etc/ragd/certs/server.pem
chown root:ragd /etc/ragd/certs/server.key /etc/ragd/certs/server.pem
chmod 0640 /etc/ragd/certs/server.key; chmod 0644 /etc/ragd/certs/server.pem
cat > /etc/ragd/ragd.toml <<EOF
[server]
socket = "/run/ragd/admin.sock"
database = "/var/lib/ragd/metadata.sqlite"
admin_gid = ""
https_listen = "$IP:8443"
tls_cert = "/etc/ragd/certs/server.pem"
tls_key = "/etc/ragd/certs/server.key"
[storage]
data_dir = "/srv/archive/rag-data"
volume_id = "$VOL"
filesystem_uuid = "$UUID"
[maintenance]
bytes_per_second = 8388608
[backup]
interval = "24h"
EOF
chown root:ragd /etc/ragd/ragd.toml
chmod 0640 /etc/ragd/ragd.toml
install -m 0644 nas_server/deployments/ragd.service /etc/systemd/system/ragd.service
mkdir -m 0755 /etc/systemd/system/ragd.service.d
cat > /etc/systemd/system/ragd.service.d/storage.conf <<'EOF'
[Unit]
RequiresMountsFor=/srv/archive/rag-data
AssertPathIsMountPoint=/srv/archive
Wants=network-online.target
After=network-online.target
[Service]
ReadWritePaths=
ReadWritePaths=/srv/archive/rag-data
EOF
chmod 0644 /etc/systemd/system/ragd.service.d/storage.conf
runuser -u ragd -- /usr/local/bin/ragctl config validate --config /etc/ragd/ragd.toml
systemd-analyze verify --recursive-errors=no /etc/systemd/system/ragd.service
systemctl daemon-reload
systemctl enable --now ragd.service
ROOT
```

`RequiresMountsFor` orders the mount; the UUID and volume marker also protect
against using the wrong filesystem. Ensure the mount itself remains configured
across reboot. systemd creates the private metadata directory and runtime socket.
The unit may recursively correct ownership of an existing state directory, which
is why this procedure requires `/var/lib/ragd` to be absent. If provisioning
fails, inspect the partial state before any retry; never replace a marker or
reuse a partially initialized path blindly.

## Verify and hand off

The admin socket requires membership in `rag-admin`, including for root. Use the commands below if sudo policy permits selecting the group. In an authorized root shell, `sg rag-admin -c 'ragctl status'` is another option. For direct administration over SSH, only add an explicitly approved operator to `rag-admin`. Start a fresh login and verify `id -nG` and `ragctl status` before issuing credentials.

```bash
systemctl is-enabled ragd.service
systemctl status ragd.service --no-pager
sudo -g rag-admin /usr/local/bin/ragctl status
sudo -g rag-admin /usr/local/bin/ragctl doctor
sudo -g rag-admin /usr/local/bin/ragctl storage stats
code=$(curl --noproxy '*' --max-time 10 -sS --cacert /etc/ragd/certs/server.pem \
  -o /dev/null -w '%{http_code}' "https://$IP:8443/api/v1/capabilities")
[[ $code = 401 ]]
printf 'HTTPS origin: https://%s:8443\n' "$IP"
```

Expect successful admin checks and HTTP `401` for the unauthenticated probe;
TLS verification must succeed without `-k`. If startup fails, inspect
`journalctl -u ragd.service -b --no-pager`, configuration validation, socket
group access, disk UUID and marker, mount availability, certificate permissions,
listener and port. For TLS failures check the IP SAN and trusted certificate.
Do not erase data to fix a mismatch. Arrange independent backups of both metadata
and file data, and plan certificate renewal before expiry.

Hand off the HTTPS origin and **public** `/etc/ragd/certs/server.pem` through a verified channel such as SSH. Check the SHA-256 fingerprint independently. Keep `server.key` private on the server. Continue with `rag skill client` for accounts, tokens and client setup.
