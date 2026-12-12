# ragd and ragctl

[從零練習 · Local walkthrough](#local-walkthrough) · [管理指令大全](../README.zh-Hant.md#管理端指令-ragctl) · [Admin commands](../README.md#admin-commands-ragctl) · [啟動參數](../README.zh-Hant.md#伺服器啟動-ragd)

[Project home](../README.md) · [Server internals](INTENT.md) · [HTTPS API](api/remote.yaml) · [Admin API](api/admin.yaml)

`ragd` owns the metadata database and data volume. `ragctl` talks to the running daemon over a **local Unix socket**. Users access private repositories through the separate HTTPS API with [the `rag` client](../nas_client/README.md).

> For a permanent installation, use the [server skill](../nas_client/skills/research-archive-git/references/server.md) or `rag skill server`. Follow the [client handoff](../nas_client/skills/research-archive-git/references/client.md) to issue a device token and verify the connection.

## First run

From the repository root, `make demo` builds the tools, launches a disposable daemon and verifies two versions of a dataset. To check a configuration without starting any service:

```sh
make build
bin/ragctl config validate --config nas_server/deployments/ragd.example.toml
bin/ragd --help
```

## Local walkthrough

**從零開始：在一台電腦扮演伺服器管理員和用戶。** 需要 [首頁列出的工具](../README.zh-Hant.md#本機體驗)。 這個練習用假的量測資料。想一鍵完成請用 `make demo`。想自己打一遍指令，請開 Linux／WSL2 的 Bash，進入含有 `Makefile` 的專案根目錄，依序執行下列步驟。每步成功才繼續。

Use one Linux or WSL2 Bash terminal, starting at the project root. This exercise uses a new local server and synthetic files. Stop on any error. For the automatic version, run `make demo` instead.

### 1. 準備練習目錄 · Prepare an isolated shell

```bash
make build
bash --noprofile --norc
```

看到新的命令提示後，再貼下一段。這個 Bash 會用自己的一份設定。`LAB` 是這次練習的資料夾。請記下畫面顯示的路徑。

Wait for the new prompt. Save the printed path. All data and credentials for this exercise go there.

```bash
umask 077
export PATH="$PWD/bin:$PATH"
LAB=$(mktemp -d /tmp/rag-lab.XXXXXXXX)
echo "$LAB"
```

確認畫面有 `/tmp/rag-lab.` 開頭的路徑，才執行下一段。`ragctl` 的捷徑只在這個 Bash 有效，會把管理指令送到練習用的服務。

Continue only if you see a directory beginning with `/tmp/rag-lab.`. The function below directs `ragctl` to this lab’s socket for this shell only.

```bash
export XDG_CONFIG_HOME="${LAB:?}/config" XDG_STATE_HOME="$LAB/state"
CFG="$XDG_CONFIG_HOME/rag"
mkdir -p "$CFG" "$XDG_STATE_HOME" "$LAB/volume" "$LAB/data"
cp nas_client/rag.example.toml "$CFG/config.toml"
ragctl() { command ragctl --socket "$LAB/admin.sock" "$@"; }
```

### 2. 啟動服務 · Start the server

先替**新建的空目錄**建立識別碼，再產生只供本機使用的 HTTPS 憑證。每行最後的 `\` 表示指令還沒打完，可以整段貼上。最後的 `&` 讓服務在背景運行。請勿改寫既有資料卷的識別檔。`127.0.0.1` 只接受來自這台電腦的連線。

Create a marker only for the **new empty** volume. Never replace an existing volume’s marker. The certificate and listener are for loopback only.

```bash
VOL=$(openssl rand -hex 16)
printf '%s\n' "$VOL" > "$LAB/volume/.rag-volume-v1-id"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
  -subj '/CN=localhost' -addext 'subjectAltName=IP:127.0.0.1' \
  -keyout "$LAB/server.key" -out "$CFG/local-ca.pem"
ragd --db "$LAB/metadata.db" --socket "$LAB/admin.sock" --admin-gid "$(id -g)" \
  --data-dir "$LAB/volume" --volume-id "$VOL" \
  --https-listen 127.0.0.1:8443 --tls-cert "$CFG/local-ca.pem" \
  --tls-key "$LAB/server.key" > "$LAB/ragd.log" 2>&1 &
RAGD_PID=$!
```

稍等一下，查服務狀態。看到運行時間就可以繼續。若連不上，執行 `tail "$LAB/ragd.log"`。若 8443 已被佔用，換一個空閒埠，同時修改 `--https-listen` 與 `$CFG/config.toml` 的 `url`。

Check for uptime. If startup fails, read `tail "$LAB/ragd.log"`. If port 8443 is busy, change it in both the listener and the copied client configuration.

```bash
ragctl status
```

### 3. 建帳戶和發鑰匙 · Create an account and a token

`field` 是這次練習用的小工具，會從 JSON（給程式讀的輸出）取一個值。下方把 Token 直接寫入私有檔案，不在終端顯示。`config validate` 檢查檔案；`capabilities` 真正連線。看到 `Transfers: enabled` 或「資料傳輸: 已啟用」才開始上傳。

The `field` helper extracts one value from a JSON result. The token goes straight to a private file. Check settings offline, then verify transfers are enabled on the running server.

```bash
field() { python3 -c 'import json,sys; print(json.load(sys.stdin)["data"][sys.argv[1]])' "$1"; }
ragctl user create alice --quota 1GiB
ragctl --json token issue alice --scope repo:read,repo:write,profile:language --expires 1h \
  | field token > "$CFG/local.token"
chmod 600 "$CFG/local.token"
rag config validate
rag capabilities
```

### 4. 上傳第一版 · Save the first version

先建立伺服器上的空倉庫，再把本機 `data` 資料夾綁到它。`REPO` 記住倉庫 ID，`COMMIT` 記住第一版的 ID。`clone` 會建立第二份工作區 `copy`。`status` 若顯示 `A  "sample.csv"`，代表這是準備上傳的新檔案。

Create an empty repository and bind the local folder. Save its repository ID and the first commit ID, then clone into a second workspace.

```bash
cd "$LAB"
printf 'time,value\n1,7\n' > data/sample.csv
REPO=$(rag --json repo create measurements | field id)
rag repo get "$REPO"
rag init "$REPO" ./data
rag status ./data
rag push ./data -m "Run 1"
COMMIT=$(rag --json repo head "$REPO" | field head)
rag clone "$REPO" ./copy
```

### 5. 更新副本並取回舊版 · Update the copy and recover the original

在 `data` 多寫一行，推送後讓 `copy` 取得第二版。把第一版另存到 `old`，最後兩條指令會印出兩個版本。

Append one row and push. Pull the latest into `copy` and export the first version into `old`. Compare the two outputs.

```bash
printf '2,9\n' >> data/sample.csv
rag push ./data -m "Run 2"
rag pull ./copy
rag log "$REPO" --limit 2
rag export "$REPO" "$COMMIT" ./old
cat copy/sample.csv
cat old/sample.csv
```

| 檔案 · File | 預期讀數 · Expected readings |
| --- | --- |
| `copy/sample.csv` | `1,7` and `2,9` |
| `old/sample.csv` | `1,7` only |

現在可在同一個終端試 [用戶端指令](../README.zh-Hant.md#用戶端指令-rag) 和 [管理指令](../README.zh-Hant.md#管理端指令-ragctl)。例如 `ragctl repo inspect alice/measurements`。用戶端和管理端指的是同一個倉庫。

You can now try the [client](../README.md#client-commands-rag) and [admin](../README.md#admin-commands-ragctl) commands here. For example, `ragctl repo inspect alice/measurements` shows the repository you just pushed.

### 6. 結束練習 · Stop the lab

只在剛才的練習終端執行。這會停止剛才啟動的背景程序，並離開練習用的 Bash。臨時目錄仍保留兩份資料、匯出的舊版和私鑰。確認不再需要後，可用檔案管理員刪除第一步印出的那個目錄。

In the same lab shell, stop the background process and leave the nested Bash session. The private directory still contains the sample files and keys. Remove that specific directory in your file manager when finished.

```bash
kill -TERM "$RAGD_PID"
wait "$RAGD_PID"
echo "$LAB"
exit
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

## Upload timings

Use `journalctl -u ragd -o cat --since "15 min ago" | grep -F 'route=pushes.'` on the server. Each JSON response records `duration_ms` from routing to response preparation, including admission, authentication and storage. Compare `pushes.manifest`, `pushes.reserve` and `pushes.finalize`. Block uploads (`pushes.objects`) overlap: measure end-to-end time on the client instead of adding block durations. These logs omit filenames and token values.

The client’s `--timeout` sets its own command deadline. Server header/body timeouts, bounded admission and the renewable 30-minute session lease remain separate. The server starts the response write budget for an admitted snapshot route after its database wait and processing. Header and request body limits still apply. If a session has already expired, inspect the workspace and server state before starting again.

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
