![Research Archive Git — Versioned storage for research data](docs/assets/archive.svg)

<p align="center">
  <a href="README.zh-Hant.md">繁體中文</a> ·
  <a href="#try-it-locally">Quick start</a> ·
  <a href="nas_server/README.md">Server guide</a> ·
  <a href="nas_server/api/remote.yaml">HTTP API</a> ·
  <a href="CONTRIBUTING.md">Contributing</a>
</p>

**Research Archive Git** stores versioned snapshots of research directories on your own Linux server. Each snapshot contains the whole directory, but `rag push` uploads only the data blocks the server is missing.

If you add a row to a small CSV next to a large instrument recording, you can recover either version of the CSV without storing a second copy of the recording. Deduplication works across one account’s private repositories.

## Try it locally

Use **Linux or WSL2** with Go 1.23+, GCC, GNU Make, Python 3 and OpenSSL. Keep workspaces on a Linux filesystem such as ext4. The first build needs access to the Go modules or a populated module cache.

```sh
git clone https://github.com/MiyagiHazuki/research-archive-git.git
cd research-archive-git
make demo
```

The demo starts a temporary HTTPS server on `127.0.0.1`, creates two snapshots, updates a clone and exports the original. It checks both copies and removes the temporary server, credentials and data. No admin account or existing NAS is needed.

```text
1  Saved f41c8f06eb37 and cloned it into a second directory.
2  Saved 0afc59bab7fd. Reused raw.bin (1 MiB); quota grew by 19 bytes.
3  Verified the latest copy and the original snapshot byte for byte.
```

Commit IDs vary between runs. The 19 bytes are the size of the new CSV, not the total network traffic.

## Work with a repository

`make build` produces three binaries in `bin/`. Configure [the server](nas_server/README.md) and [a client profile](nas_client/rag.example.toml) before using your own data.

```sh
bin/rag config validate
bin/rag repo create measurements        # Copy the returned ID into REPO_ID
bin/rag init "$REPO_ID" ./measurements  # Existing directory, empty remote repository
bin/rag status ./measurements
bin/rag push ./measurements -m "First run"
bin/rag log "$REPO_ID"
bin/rag clone "$REPO_ID" ./copy         # New destination
```

- **Interrupted transfer?** `bin/rag resume ./measurements` continues the recorded operation.
- **Need an older snapshot?** `bin/rag export "$REPO_ID" "$COMMIT_ID" ./recovered` writes a separate copy without changing the latest version.
- **Local edits or a newer remote version?** Pull stops on local edits. Push rejects a stale base. History is linear; there is no automatic merge.

Snapshots include hidden files. Git ignore rules do not filter the directory. Use a dedicated data directory and keep credentials outside it.

## Inside the project

| Tool | Responsibility | Reference |
| --- | --- | --- |
| `rag` | Scans files, computes FastCDC chunks and SHA-256 IDs, transfers snapshots and verifies downloads. | [Client commands · 繁中](nas_client/README.md) · [Client design](nas_client/INTENT.md) |
| `ragd` | Owns metadata in SQLite, block storage, quotas, leases and atomic commits. | [Server design](nas_server/INTENT.md) · [Object format](nas_server/api/object-format-v1.md) |
| `ragctl` | Manages accounts, tokens, maintenance and backups over the local Unix socket. | [Operations](nas_server/README.md) · [Admin API](nas_server/api/admin.yaml) |

The commands are Git-inspired. The storage format and [transfer protocol](nas_server/api/push-manifest-v1.md) are specific to this project. Snapshots share one storage volume; keep an independent copy of important data.

Run `make check` for formatting, static checks and local tests. See [Contributing](CONTRIBUTING.md) for the race detector and memory workload, and [Security](SECURITY.md) for private reporting.
