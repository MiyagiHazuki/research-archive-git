# ragd and ragctl

[Project home](../README.md) · [Server internals](INTENT.md) · [HTTPS API](api/remote.yaml) · [Admin API](api/admin.yaml)

`ragd` owns the metadata database and data volume. `ragctl` talks to the running daemon over a **local Unix socket**. Users access private repositories through the separate HTTPS API with [the `rag` client](../nas_client/README.md).

## First run

From the repository root, `make demo` builds the tools, launches a disposable daemon and verifies two versions of a dataset. To check a configuration without starting any service:

```sh
make build
bin/ragctl config validate --config nas_server/deployments/ragd.example.toml
bin/ragd --help
```

## Configure a server

Start with [ragd.example.toml](deployments/ragd.example.toml). Copy it outside the checkout and edit the existing keys. The example enables only local administration. Command-line flags override the corresponding TOML values.

| To enable | Required settings |
| --- | --- |
| Local administration | A private, writable database directory and a socket directory reachable by the admin group. `server.admin_gid` defaults to the `rag-admin` group. |
| Repository metadata over HTTPS | Set `server.https_listen`, `server.tls_cert` and `server.tls_key` together. Use `127.0.0.1:8443` for a local instance. The certificate must cover the configured host or IP. |
| File transfers | Set `storage.data_dir` to a private volume root and `storage.volume_id` to the 32 lowercase hex digits in its `.rag-volume-v1-id` marker. Optionally pin `storage.filesystem_uuid` on a host with udev. |

Use separate directories for the database and file data. Provision a fresh volume marker only when initializing an **empty** volume. A mismatched marker protects an existing volume from an accidental rebind. See [the isolated example](../scripts/demo.py) for a complete local setup.

The [systemd unit](deployments/ragd.service) expects a dedicated `ragd` account, membership in `rag-admin`, a binary at `/usr/local/bin/ragd`, and `/etc/ragd/ragd.toml`. Its writable data path is `/srv/rag-data`. On cgroup v2 the unit sets `MemoryHigh=384M` and `MemoryMax=512M`. Running the binary directly applies its Go and SQLite memory settings; the systemd limits require the unit.

## Operations

With the default socket and an authorized local account:

```sh
bin/ragctl status
bin/ragctl user create alice --quota 10GiB
bin/ragctl user inspect alice
bin/ragctl doctor
```

Use `--socket /absolute/path` for a custom socket. Issue a separate token per device; the secret appears **once**. Give readers `repo:read`. A client that pushes also needs `repo:write`. Account language settings use a separate `profile:language` scope. Keep tokens out of shell arguments, logs and the directory being archived.

```sh
bin/ragctl token issue --help
bin/ragctl backup --help
bin/ragctl verify --help
```

Metadata backups contain the catalog and references to blocks. Protect both the metadata **and** the data volume with independent backups. The user command `rag restore` creates a repository version; the administrative `ragctl backup restore` replaces server metadata and revokes captured credentials.
