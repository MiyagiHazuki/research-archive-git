# rag

[用戶端指令大全](../README.zh-Hant.md#用戶端指令-rag) · [Client commands](../README.md#client-commands-rag) · [從零開始練習](../nas_server/README.md#local-walkthrough) · [設定範例](rag.example.toml) · [架構設計](docs/CLIENT_ARCHITECTURE.md)

> **Agent 設定**：請 Agent 執行 `rag skill`。第一次連線或更換裝置 Token，讀 `rag skill client`；架設新伺服器，讀 `rag skill server`。三份文件都內建在 `rag`，尚未設定帳戶時也能讀取。舊版沒有這個指令時，請讀[倉庫裡的 Skill](skills/research-archive-git/SKILL.md)。

**先選一條路。** 已有伺服器和 Token，照下面設定。沒有伺服器，回到專案根目錄執行 `make demo`，或照[本機實作](../nas_server/README.md#local-walkthrough)自己建一個練習帳戶。

如果 Agent 支援從目錄載入 Skill，也可以把[整個 Skill 目錄](skills/research-archive-git)複製到它的技能資料夾。只有新版 `rag` 執行檔時，以下指令可在目前位置建立同樣的目錄，遇到同名目錄會停止：

```bash
(
  set -eu
  mkdir research-archive-git
  cd research-archive-git
  mkdir references
  rag skill > SKILL.md
  rag skill server > references/server.md
  rag skill client > references/client.md
)
```

## 第一次設定

這裡從含有 `Makefile` 的專案根目錄開始。適用 Linux 或 WSL2，需 Go 1.23 以上、GCC、CGO 和 GNU Make。請把資料和 Token 放在 Linux 檔案系統，例如 WSL 的家目錄。目錄切換需要擴充屬性、`O_TMPFILE` 和 `renameat2` 支援。

From the project root, build the client and create a private settings directory. Ask the administrator for the HTTPS address, a device token and, for a private certificate authority, its public CA certificate.

### 1. 建置程式並複製設定範例

```bash
make build
export PATH="$PWD/bin:$PATH"
CFG="${XDG_CONFIG_HOME:-$HOME/.config}/rag"
mkdir -p "$CFG"
chmod 700 "$CFG"
if [[ ! -e "$CFG/config.toml" && ! -L "$CFG/config.toml" ]]; then
  cp nas_client/rag.example.toml "$CFG/config.toml"
fi
echo "$CFG/config.toml"
```

這段指令只在設定檔不存在時複製範例。用文字編輯器開啟最後印出的檔案，例如 `nano "$CFG/config.toml"`。若使用 nano，修改後按 Ctrl+O、Enter 寫入，再按 Ctrl+X 離開。

### 2. 填入伺服器位址

Edit the copied file. Use the server’s HTTPS origin only, without `/api/v1`. Relative paths start in the folder containing the configuration file.

```toml
default_remote = "local"
language = "zh-Hant"

[remotes.local]
url = "https://127.0.0.1:8443"
token_file = "local.token"
ca_file = "local-ca.pem"
```

| 設定 | 要填什麼 |
| --- | --- |
| `url` | 管理員給你的 HTTPS 網址，例如 `https://nas.example.org:8443`。`127.0.0.1` 只適用伺服器就在這台電腦時。不要加 `/api/v1`。 |
| `token_file` | 放 Token 的**檔名**。請勿在 TOML 寫入 Token 本身。 |
| `ca_file` | 把管理員提供的公開 CA 憑證放到 `$CFG/local-ca.pem`。若系統已信任伺服器，刪除這一行。用戶端不需要伺服器私鑰。 |
| `default_remote` | 選哪一組設定。`local` 對應 `[remotes.local]`，可用 `rag --remote local quota` 臨時指定。 |
| `language` | 本機介面語言：`zh-Hant`、`zh-Hans` 或 `en`。 |

### 3. 存放 Token

先貼上整段指令。看到 `Token:` 後，貼上管理員給你的**秘密值**，按 Enter。輸入時畫面不顯示字元是正常的。請勿貼 Token ID 或說明文字。這段適用上方的 `local.token` 檔名。若檔案已存在，請先確認是否已經設定過。

Paste only the token secret when prompted. Input is hidden. The following creates a private file and refuses to overwrite an existing one.

```bash
(
  umask 077
  set -C
  read -rsp 'Token: ' secret || exit 1
  printf '\n'
  printf '%s\n' "$secret" > "${CFG:?}/local.token"
)
```

請讓這個檔案只屬於目前 Linux 使用者，權限 `0600`（只有本人能讀寫）。用普通檔案，不要用連結。整個設定目錄都要放在要上傳的資料夾之外。

### 4. 分開檢查設定與連線

```bash
rag config validate
rag capabilities
rag quota
```

第一條只讀本機設定和憑證。第二條才連上伺服器，應看到「資料傳輸: 已啟用」或 `Transfers: enabled`。第三條會顯示帳戶剩餘容量。

The first command checks local files. The second tests HTTPS and transfer availability. The last shows your quota.

## 接下來做什麼

- **第一次上傳**：先建空倉庫，再綁定已有的資料夾。照[第一次上傳](../README.zh-Hant.md#用戶端指令-rag)操作。
- **換一台電腦**：用 `rag repo list` 找倉庫 ID，再用 [`clone`](../README.zh-Hant.md#上傳下載和續傳) 下載到新目錄。
- **想看舊檔**：先 [`export` 另存一份](../README.zh-Hant.md#找舊版和還原)。確認要改遠端最新版才使用 `restore`。
- **收到錯誤**：查[常見錯誤](../README.zh-Hant.md#常見錯誤)。換終端後若找不到 `rag`，在專案根目錄重新執行 `export PATH="$PWD/bin:$PATH"`。

只建置用戶端時，可在 `nas_client/` 執行 `go build -o ./bin/rag ./cmd/rag`，再用 `./bin/rag --language zh-Hant --help`。建置時需有同層的 `nas_server/`。本機驗收請回專案根目錄執行 `make check`。
