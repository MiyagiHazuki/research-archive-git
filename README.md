![Research Archive Git — Versioned storage for research data](docs/assets/archive.svg)

<p align="center">
  <a href="README.zh-Hant.md">繁體中文指令大全</a> ·
  <a href="#client-commands-rag">Client</a> ·
  <a href="#admin-commands-ragctl">Administration</a> ·
  <a href="#start-the-server-ragd">Server</a> ·
  <a href="#troubleshooting">Troubleshooting</a>
</p>

> **Set up with an agent** · [Skill](nas_client/skills/research-archive-git/SKILL.md) · [Install the server](nas_client/skills/research-archive-git/references/server.md) · [Connect a client](nas_client/skills/research-archive-git/references/client.md)
>
> Give your agent the prompt below. It installs `ragd` on the NAS, then connects `rag` using the server’s HTTPS address, public certificate and a device token. If the NAS is already running, it only needs client setup. Keep passwords and tokens out of the prompt.

```text
Start with rag skill. If that command is unavailable, read:
https://github.com/MiyagiHazuki/research-archive-git/blob/main/nas_client/skills/research-archive-git/SKILL.md
Ask once for missing host, disk, network and account details. Reuse a working NAS;
otherwise install ragd as a service with the approved storage. Pair this client, test upload
and download in a disposable repository, compare the files and remove only the test data.
Report the endpoint, quota and commands I can use next. Never print secrets.
```

> **Already connected?** Try: “Run `rag --json config show` and `rag quota`, then upload `./measurements` to my repository.” The client uses its saved device token. The agent needs no password for transfers. Creating users or issuing tokens still requires server administration.

## Command guide for beginners

**First time here? Run `make demo` from the project root.** It starts a temporary server on your computer, saves two versions of a dataset and retrieves the first. You need neither a NAS nor an existing account.

| I want to… | Where to run it | Start here |
| --- | --- | --- |
| See a complete round trip | Your computer | [`make demo`](#try-it-locally) |
| Start a server, issue a token and save my first file | One local practice machine | [Step-by-step walkthrough](nas_server/README.md#local-walkthrough) |
| Upload, download, resume or recover files | The computer with your data | [`rag --help` · Client](#client-commands-rag) |
| Manage accounts, space, tokens and backups | Server host | [`ragctl status` · Administration](#admin-commands-ragctl) |
| Start the service and attach storage | Server host | [`ragd --help` · Server](#start-the-server-ragd) |
| Build, test or clean up | Project root | [`make help` · Build tools](#development-commands-make) |

**Research Archive Git** stores versioned snapshots of research directories on your own Linux server. If you edit a small CSV next to a large instrument recording, you can retrieve either version without storing a second copy of the recording. Deduplication works across one account’s private repositories.

## Try it locally

Use **Linux or WSL2** with Go 1.23+, GCC, GNU Make, Python 3 and OpenSSL. Keep workspaces on a Linux filesystem such as ext4. The first build may download Go modules and the patched toolchain selected in each `go.mod`. For offline builds, cache both first.

```sh
git clone https://github.com/MiyagiHazuki/research-archive-git.git
cd research-archive-git
make demo
```

The demo starts a temporary HTTPS server on `127.0.0.1`, creates two snapshots, updates a clone and exports the original. It checks both copies, then shuts down the server and deletes the credentials and data. To try commands yourself, use the [walkthrough](nas_server/README.md#local-walkthrough) or your own server.

```text
1  Saved f41c8f06eb37 and cloned it into a second directory.
2  Saved 0afc59bab7fd. Reused raw.bin (1 MiB); quota grew by 19 bytes.
3  Verified the latest copy and the original snapshot byte for byte.
```

Commit IDs vary between runs. The 19 bytes are the size of the new CSV, not the total network traffic.

### How to read the examples

Use a Bash terminal on Linux or WSL2. From the project root (the folder with `Makefile`), build the programs and make them available by name in this terminal:

```bash
make build
export PATH="$PWD/bin:$PATH"
```

Use `rag --help` or `ragctl --help` to see the available commands.

**Pick the row you need. Do not run every command in a table.** The path `./data` means the `data` folder under your current directory. Quote paths containing spaces, for example `rag status "./lab data"`.

| In an example | Where to get the value |
| --- | --- |
| `alice` and `measurements` | Replace the example account and repository names with yours. |
| `"$REPO"` | The full 32-character repository ID from `rag repo list`. |
| `"$COMMIT"` | The full 64-character version ID from `rag log "$REPO"`. `rag repo head` reports the server’s latest version. `rag status` shows the last version synced locally. |
| `"$CURSOR"` and `"$NEXT"` | The continuation value at the end of a page. No continuation means you reached the end. |

A dollar sign tells Bash to use a saved value. For example, run `rag repo list`, type `read -rp 'Paste repository ID: ' REPO`, paste the ID and press Enter. Now `rag repo get "$REPO"` works as written. Repeat in a new terminal or replace the whole `"$REPO"` with the actual ID.

## Client commands: rag

[Connection](#connect-and-check-space) · [Repositories](#create-and-find-repositories) · [Transfers](#upload-download-and-resume) · [History](#find-and-recover-old-versions) · [Language](#account-language)

Run these on the computer with your data. Get the HTTPS address and a token (an access key) from the administrator. Follow [client setup](nas_client/README.md#第一次設定). Downloads need `repo:read`. Push and restore need both `repo:read` and `repo:write`.

**Already have data on the server?** Get the ID with `rag repo list` and run `rag clone "$REPO" ./copy`. Skip the first upload below.

**First upload:** start one level above an existing, unlinked `data` folder. Check for hidden files. Snapshots include them and ignore Git exclusion rules. Keep keys and tokens outside.

```bash
rag config validate
rag capabilities
rag repo create measurements
```

The reply looks like this. `HEAD: -` indicates an empty repository.

```text
alice/measurements
ID: ecc6a924cd3ec6bfb1aef5a20e5c05a9
HEAD: -
```

Run this line, paste the 32 characters following `ID:` in **your** output and press Enter.

```bash
read -rp 'Paste repository ID: ' REPO
```

```bash
rag init "$REPO" ./data
rag status ./data
```

Check the files shown by `status` before uploading the first version.

```bash
rag push ./data -m "First run"
rag log "$REPO" --limit 5
```

Look for the new commit ID and “First run”. For later edits, repeat `status` and `push`.

### Connect and check space

| Goal | Example | Result |
| --- | --- | --- |
| Give an agent the instructions | `rag skill` | Prints the [Skill](nas_client/skills/research-archive-git/SKILL.md) offline. Use `rag skill server` for installation and `rag skill client` for pairing or token rotation. |
| Which profile will the agent use? | `rag --json config show` | Shows the selected server and any recorded account, scopes and expiry offline. New settings live in `~/.rag_nas/config.toml`. No token or key paths are printed. |
| Are my settings readable? | `rag config validate` | Checks the URL, token file and CA offline. Test the connection next. |
| Can I transfer files? | `rag capabilities` | Connects and reports transfer availability and block size limits. |
| How much space is left? | `rag quota` | Shows used, reserved and available bytes, plus object counts and limits. |

**Global flags:** `rag --config ./my.toml --remote local quota` selects the file and its `[remotes.local]` entry. `rag --language en quota` switches one invocation. `rag --json quota` prints structured output for scripts. `rag help push`, `rag push --help` and `rag push -h` show usage.

### Create and find repositories

| Goal | Example | Result |
| --- | --- | --- |
| Create storage for a dataset | `rag repo create measurements` | Creates a private, empty repository. Save its `ID`. `HEAD: -` means there is no version yet. |
| Find a repository ID | `rag repo list --limit 10` | Lists your repositories. Add `--cursor "$CURSOR"` using the continuation printed on the previous page. |
| Check the target | `rag repo get "$REPO"` | Shows the owner, name, ID and latest version. Check this before deleting. |
| Look up the latest version | `rag repo head "$REPO"` | Prints the server’s current commit ID without downloading files. |

Names use 1–64 ASCII letters, digits or `. _ -` and start with a letter or digit. Both `repo list` and `log` accept `--limit` from 1 to 256, default 100. Use the cursor returned by that same type of listing.

### Upload, download and resume

**Large project?** Allow up to three hours with `rag push ./data --timeout 3h`. The default is **one hour per command**, shared by scanning, requests, retries and final verification. Put `timeout = "2h"` above the first section in `config.toml` to change the default. A command-line value takes priority. Use a positive duration with units: `45m`, `90m` or `2h30m`. The flag works before or after the command, including `rag --timeout 2h pull ./copy`.

| Goal | Example | Result |
| --- | --- | --- |
| Start with local files | `rag init "$REPO" ./data` | Links an existing folder to an **empty** repository. Upload separately. |
| Preview changes | `rag status ./data` | Compares against the last local baseline offline. `A` added, `M` modified, `D` deleted. `PENDING` indicates unfinished work. |
| Save a version | `rag push ./data -m "Run 1"` | Uploads missing blocks. `-m` or `--message` adds an optional note. An unchanged snapshot adds no version. |
| Download for the first time | `rag clone "$REPO" ./copy` | Creates a linked copy in a **new** folder. Use it for later pushes and pulls. |
| Refresh an existing copy | `rag pull ./copy` | Run from outside `copy`. Stops on local edits. Allow room for both trees and cached blocks. |
| Continue after interruption | `rag resume ./data` | Use the original path. For clone or export use the **destination**. Also checks an interrupted restore. |
| Cancel unfinished work | `rag abort ./data` | Cancels pending uploads or downloads. Committed versions stay. Use `resume` if a directory switch or restore needs to finish. |

`status`, `push`, `resume`, `abort` and `restore` default to the current directory when you omit the workspace. `pull` requires a path. Keep interrupted workspaces at the original location.

### Find and recover old versions

Run `rag log "$REPO"`, then `read -rp 'Paste commit ID: ' COMMIT`. **Use `export` to view old data. Use `restore` when the old contents should become the latest version for everyone.** The three client operations marked `--confirm` have no `--dry-run` mode.

| Goal | Example | Result |
| --- | --- | --- |
| Find a version ID | `rag log "$REPO" --limit 5` | Newest first. Pruned entries retain the record only. Add `--cursor "$CURSOR"` to start at that commit, inclusive. |
| Recover one file safely | `rag export "$REPO" "$COMMIT" ./old` | Exports into a new, unlinked `old` folder. Copy the file you need. The server and workspace stay as they were. |
| Restore the repository | `rag restore "$COMMIT" ./copy --confirm` | **Changes the server.** From a current workspace, append a version with the old contents. History stays. Then run `rag pull ./copy`. |
| Prune one snapshot | `rag prune "$REPO" "$COMMIT" --confirm` | **Irreversible.** Keeps the record, removes the ability to download this version. HEAD is protected. |
| Delete a repository | `rag repo delete "$REPO" --confirm` | **Deletes the server repository and its available snapshots** and stops transfers. Local files remain. Ask an admin for a preview. |

### Account language

All three commands need `profile:language`. To change the local client’s everyday display language instead, put `language = "en"` before the first section in your client configuration.

| Goal | Example | Result |
| --- | --- | --- |
| Read the preference | `rag language get` | Shows the account language on the server, possibly unset. |
| Set a preference | `rag language set zh-Hant` | Saves Traditional Chinese for the account. Other values: `en` and `zh-Hans`. |
| Reset the preference | `rag language reset` | Clears the server preference. Local settings are preserved. |

## Admin commands: ragctl

[Health](#check-the-server) · [Accounts](#accounts-and-quotas) · [Tokens](#issue-and-revoke-tokens) · [Transfers](#repositories-and-transfers) · [Maintenance](#verification-cleanup-and-repair) · [Backups](#metadata-backups-and-recovery) · [Jobs](#background-jobs-and-audit-records) · [Language](#admin-display-language)

Use these **on the Linux host running `ragd`**. The admin tool uses a local channel called a Unix socket. You need membership in the configured admin group, normally `rag-admin`. A client token does not grant admin access. Configuration checks and language settings work offline.

**`--dry-run` previews a change.** For example, `ragctl repo delete alice/measurements --dry-run` reports how many items would be affected. Check the owner, repository and counts. Only if you intend to delete it, replace `--dry-run` with `--confirm`. Pick exactly one. Changes without a preview option take effect immediately.

| Variable | Where to find it |
| --- | --- |
| `"$TOKEN_ID"` | The public ID from `ragctl token list alice`. Never paste the secret here. |
| `"$SID"` | The transfer session ID from `ragctl tx list`. |
| `"$JOB"` | The ID returned when a background job starts, also in `ragctl job list`. |
| `"$BACKUP"` | A backup ID from `ragctl backup list`. |

For example, type `read -rp 'Paste job ID: ' JOB`, paste the ID and press Enter. Then run `ragctl job inspect "$JOB"`.

### Check the server

| Goal | Example | Result |
| --- | --- | --- |
| Validate a configuration | `ragctl config validate --config nas_server/deployments/ragd.example.toml` | Checks the syntax and settings offline. Omitting `--config` checks `/etc/ragd/ragd.toml` or built-in defaults if absent. |
| Is the daemon running? | `ragctl status` | Shows uptime, maintenance status, live connections and limits. |
| Find a problem | `ragctl doctor` | Checks storage, permissions, database health and quota accounting. Read failing checks first. |
| Check physical storage | `ragctl storage stats` | Reports system and data disk usage, including staging and pending reclamation. |

**Global flags:** the default socket is `/run/ragd/admin.sock`. For a different socket use, for example, `ragctl --socket /tmp/lab/admin.sock status`. `ragctl --json status` prints structured output. `ragctl help user create` and `ragctl user create --help` show usage. `-h` is shorthand.

### Accounts and quotas

| Goal | Example | Result |
| --- | --- | --- |
| Create an account | `ragctl user create alice --quota 10GiB` | Creates the NAS account `alice`. A quota is required. Add `--max-objects 50000` to cap object usage. |
| List accounts | `ragctl user list` | Shows all NAS accounts. |
| Inspect one account | `ragctl user inspect alice` | Shows account status, quota and repository count. |
| Check a quota | `ragctl quota show alice` | Shows used, reserved and available space. Omit `alice` to see all accounts. |
| Change the limit | `ragctl quota set alice --limit 20GiB` | **Immediate.** Add `--max-objects 80000` to change that cap, otherwise it stays. Limits must cover used plus reserved. |
| Suspend access | `ragctl user disable alice --dry-run` | Preview. `--confirm` stops active transfers and revokes tokens. Repositories stay. |
| Enable access | `ragctl user enable alice` | **Immediate.** Issue new tokens; revoked tokens stay revoked. |
| Delete an account | `ragctl user delete alice --dry-run` | Preview. `--confirm` deletes the account and **all its repositories**. |

Sizes use positive integers. `10GB` is 10,000,000,000 bytes; `10GiB` is 10,737,418,240 bytes. Also accepted: a bare byte count, `B`, `KB`, `MB`, `TB`, `KiB`, `MiB` or `TiB`. Object quotas count blocks and metadata, so one file can use multiple objects.

### Issue and revoke tokens

Issue a separate key per device. The required `--scope` accepts comma-separated values without spaces: `repo:read` for reading, `repo:write` for writing and `profile:language` for account language settings. Tokens default to 30 days. Use `--expires 30m` or `--expires 24h` for a shorter lifetime. Even JSON output contains the secret when issued. Keep it private.

| Goal | Example | Result |
| --- | --- | --- |
| Grant read and write access | `ragctl token issue alice --scope repo:read,repo:write --expires 24h` | Issues a token valid for 24 hours. **The secret appears only once.** Deliver it privately. |
| Find a token ID | `ragctl token list alice` | Lists public IDs, permissions, expiry and status. Secrets cannot be retrieved. |
| Revoke a lost key | `ragctl token revoke "$TOKEN_ID"` | Use the **public ID** from the list. Takes effect immediately without `--confirm`. |

### Repositories and transfers

| Goal | Example | Result |
| --- | --- | --- |
| List repositories | `ragctl repo list --user alice` | Omit `--user alice` to list all owners. |
| Inspect a repository | `ragctl repo inspect alice/measurements` | Use `owner/name` to get HEAD and snapshot statistics. |
| Preview repository deletion | `ragctl repo delete alice/measurements --dry-run` | Check the affected counts. `--confirm` deletes by **owner/name**, never by client ID. |
| Find uploads | `ragctl tx list --state UPLOADING` | A session is one transfer record. Omit the filter to include all states, even completed sessions. |
| Inspect a transfer | `ragctl tx inspect "$SID"` | Use the session ID from `tx list` for the target, state and expiry. |
| Stop a stuck transfer | `ragctl tx abort "$SID" --dry-run` | Preview. `--confirm` stops an active transfer and releases reservations. Committed versions stay. |

States: `CREATED`, `RESERVED`, `UPLOADING` and `VERIFYING` are active. `COMMITTED`, `ABORTED`, `EXPIRED` and `FAILED` have ended.

### Verification, cleanup and repair

| Goal | Example | Result |
| --- | --- | --- |
| Find missing files | `ragctl verify` | Quickly checks the index against stored files. Add `--user alice` to narrow the scan. |
| Detect damaged content | `ragctl verify --deep --user alice` | Starts a background job to recheck SHA-256 hashes. Omit `--user alice` to check all accounts. |
| Estimate reclaimable space | `ragctl gc run --dry-run` | Preview. `--confirm` starts background deletion of blocks unprotected for at least 24 hours. |
| Check garbage collection | `ragctl gc status` | Shows the latest run and reclaimed space, even while running. |
| Investigate quota drift | `ragctl reconcile --dry-run` | Preview. `--confirm` pauses access during maintenance, recalculates quotas and removes orphaned temporary files. |

Garbage collection (`gc`) frees disk space. After pruning, a block can still be protected by another snapshot, transfer or backup.

### Metadata backups and recovery

| Goal | Example | Result |
| --- | --- | --- |
| Back up metadata | `ragctl backup meta` | Runs in the background on the data volume by default. The creation job ID doubles as the backup ID. |
| Find a backup ID | `ragctl backup list --limit 10` | Newest first. Limit 1–200, default 100. Continue with `--after "$NEXT"` using the previous page’s `next`. |
| Check a backup | `ragctl backup verify "$BACKUP"` | Verifies size, digest, database integrity and recorded references without replacing anything. |
| Preview a server restore | `ragctl backup restore "$BACKUP" --dry-run` | Validates the backup only. **`--confirm` replaces server-wide metadata**, ends captured transfers and revokes previous tokens. |

Metadata covers accounts, indexes and version records. A metadata backup protects referenced blocks but leaves them on the data volume. Keep an independent backup. For a custom location, use `ragctl backup meta --dest /srv/rag-data/private-backups`. The directory must already exist, be private to the `ragd` user and writable by the service.

Example: after `ragctl backup meta`, check `ragctl job inspect "$JOB"` until it says `done`. Then run `ragctl backup verify "$JOB"`. Restoring that backup starts a separate job with its own ID.

### Background jobs and audit records

| Goal | Example | Result |
| --- | --- | --- |
| Find running jobs | `ragctl job list --state running` | Omit the filter for recent jobs. States: `running`, `done`, `failed` and `canceled`. |
| Check for success | `ragctl job inspect "$JOB"` | Shows progress, duration and errors. An ID means accepted; `done` means success. |
| Cancel a background job | `ragctl job cancel "$JOB" --dry-run` | Preview. `--confirm` requests a safe stop. Inspect it again to check the outcome. |
| Review admin activity | `ragctl audit list --limit 20` | Lists recent calls, times and outcomes. Limit 1–1000, default 100. |

Find account creations since a given time: `ragctl audit list --since 2025-01-01T00:00:00Z --action user.create --limit 20`. The `Z` means UTC. See `ragctl audit list --help` for accepted action names.

### Admin display language

All four work offline and only affect `ragctl` for this Linux user. `ragctl --language en status` overrides one run. Values: `en` (English), `zh-Hant` (Traditional Chinese), `zh-Hans` (Simplified Chinese).

| Goal | Example | Result |
| --- | --- | --- |
| List languages | `ragctl language list` | Displays available names and codes. |
| Explain the current choice | `ragctl language get` | Reports the saved preference, active language and source. |
| Save a preference | `ragctl language set zh-Hant` | Saves Traditional Chinese for the current Linux user. |
| Return to automatic selection | `ragctl language reset` | Clears the preference. The flag, environment or system locale then selects the language. |

## Start the server: ragd

`ragd` runs the service. `ragctl status` asks the service how it is doing. Users who only transfer data can skip this section.

**Starting from scratch?** Follow the [local walkthrough](nas_server/README.md#local-walkthrough). **Already configured?** Run `ragctl config validate --config /etc/ragd/ragd.toml` first. If the check passes and no instance owns that database, run `ragd --config /etc/ragd/ragd.toml` in the foreground. Leave the terminal open and run `ragctl status` in another. Press Ctrl+C to stop the foreground server.

If systemd already manages the daemon, check `systemctl status ragd` instead of launching another copy. The [example configuration](nas_server/deployments/ragd.example.toml) starts with local administration only. To transfer data, set all three HTTPS options and both volume options below.

| Example flag | Purpose |
| --- | --- |
| `--config /etc/ragd/ragd.toml` | Load this TOML file. Explicit flags win. Pass the path when launching the daemon yourself. |
| `--db /var/lib/ragd/metadata.sqlite` | SQLite file for accounts and history. Use an absolute path in a private directory. |
| `--socket /run/ragd/admin.sock` | Local admin socket. Its parent must exist. Give `ragctl` the same path. |
| `--admin-gid "$(id -g)"` | For a lab, allow the current Linux group. The default looks up the `rag-admin` group. |
| `--https-listen 127.0.0.1:8443` | Listen on loopback only. For other machines choose a reachable server address. Supply both TLS flags below. |
| `--tls-cert /etc/ragd/certs/server.pem` | PEM certificate chain covering the hostname or IP the client uses. |
| `--tls-key /etc/ragd/certs/server.key` | Matching private key. Restrict access to the service account. Never give this to clients. |
| `--data-dir /srv/rag-data` | Private directory for file contents. Set together with `--volume-id` to enable transfers. |
| `--volume-id "$VOL"` | `VOL` must match the 32 lowercase hex digits in the volume’s `.rag-volume-v1-id` marker. |
| `--filesystem-uuid "$UUID"` | Optional extra disk check. Use the filesystem UUID from udev, separate from the volume marker. |
| `--maintenance-bytes-per-second 8388608` | Pace maintenance I/O in bytes per second. Default 8 MiB/s, range 1–1073741824. |
| `--backup-interval 24h` | Time between automatic metadata backups. Default 24 hours, range `1h`–`8760h`. |
| `-h, --help` | Show flags and defaults without starting the service. |

## Troubleshooting

Add `--json`, for example `rag --json status ./data`. Look for `error.code` on failure.

| Symptom | Next step |
| --- | --- |
| `command not found` | From the project root, run `make build` and then `export PATH="$PWD/bin:$PATH"`. |
| `invalid_token_file` | Check that you own the one-line token file, its mode is `0600` or `0400` and it has no links. |
| `insufficient_scope` | Request a token with the missing scope. Write permission does not include read permission. |
| `transfers_disabled` | Ask the admin to check volume settings. Listing repositories works even without file transfers. |
| `destination_exists` | Pick a new destination for clone or export. To update an existing linked copy, use `pull`. |
| `local_changes` / `head_conflict` | Keep your folder. Run `rag clone "$REPO" ./latest`, copy in the edits you need and run `rag push ./latest`. |
| `timeout` (exit 5) | Run `rag status ./data` first. If pending, use `rag resume ./data --timeout 3h` at the original path. A lost final reply may hide a successful commit. |
| `pending_transfer` / `restore_pending` | Check `rag status ./data`, then use `rag resume ./data`. Reconcile an interrupted restore before requesting another. |
| `quota_exceeded` / `insufficient_storage` | Check account limits with `rag quota` for the first. Ask an admin to check physical space with `ragctl storage stats` for the second. |
| `ragctl status` unavailable | Check that `ragd` is running, the socket paths agree and your Linux account belongs to the admin group. |

## Development commands: make

Run these in the project root, where `Makefile` lives. Run `make deps` before testing for the first time.

| Command | Purpose |
| --- | --- |
| `make help` | Show common targets. Plain `make` also works. |
| `make deps` | Download both modules’ dependencies before offline tests. |
| `make build` | Build all three programs under `bin/`. |
| `make demo` | Run the disposable local two-version demo. |
| `make fmt-check` | List Go files that need formatting, without editing them. |
| `make vet` | Use `go vet` to flag suspicious code. |
| `make security` | Verify both module caches and check known advisories online with `govulncheck`. |
| `make test` | Run local package and integration tests for both modules. |
| `make check` | Check formatting, vet and test before submitting changes. |
| `make race` | Run the suite with the Go race detector. |
| `make upload-bench` | Time a synthetic 3,770-file push and its server phases over loopback. Allow 4 GiB free. |
| `make memory` | Measure peak server memory during 16 parallel manifest uploads. Allow several hundred MiB of temporary disk. |
| `make clean` | Remove the three built binaries, leaving your datasets in place. |

## Inside the project

| Tool | Responsibility | Reference |
| --- | --- | --- |
| `rag` | Scans files, computes FastCDC chunks and SHA-256 IDs, transfers snapshots and verifies downloads. | [Client commands · 繁中](nas_client/README.md) · [Client design](nas_client/INTENT.md) |
| `ragd` | Owns metadata in SQLite, block storage, quotas, leases and atomic commits. | [Server design](nas_server/INTENT.md) · [Object format](nas_server/api/object-format-v1.md) |
| `ragctl` | Manages accounts, tokens, maintenance and backups over the local Unix socket. | [Operations](nas_server/README.md) · [Admin API](nas_server/api/admin.yaml) |

The commands are Git-inspired. The storage format and [transfer protocol](nas_server/api/push-manifest-v1.md) are specific to this project. Snapshots share one storage volume; keep an independent copy of important data.

Run `make check` for formatting, static checks and local tests. See [Contributing](CONTRIBUTING.md) for the race detector and memory workload, and [Security](SECURITY.md) for private reporting.
