# `rag` 用戶端架構與目錄設計

第一階段設計 · 已確認 · 服務端基準 `48f581c`

建議在 `nas_client/` 開發一個獨立的 Go CLI，執行檔命名為 **`rag`**。使用者主動執行 Clone、Push、Pull；每個工作目錄綁定一個私有倉庫，跟隨一條線性歷史。`rag` 負責掃描、分塊、傳輸和還原檔案，`ragd` 決定誰有權存取、容量是否足夠，以及哪個版本已提交。首版不設背景同步、分支合併或第二個守護程式。

此文件保留第一階段的設計決策。實際命令請看[快速使用說明](../README.md)或執行 `rag --help`。

評審時建議先看[模組邊界](#2-模組與介面邊界)和[目錄樹](#3-目標倉庫目錄樹)，再看[工作區與傳輸流程](#5-工作區與傳輸流程)。其中 `HEAD` 是服務端目前版本，`base_head` 是本次修改所依據的版本；租約是服務端在期限內為傳輸保留物件的承諾。

## 1. 從服務端沿用的設計原則

| 已有實作與依據 | `rag` 的對應決策 |
| --- | --- |
| [`ragd` 的組裝入口](../../nas_server/cmd/ragd/main.go)先恢復持久狀態，再注入服務，分開 HTTPS 和本機管理 socket。 | 一支執行檔、一次命令一個生命週期。先解析設定和檢查未完成操作，再使用需要的資源。只連使用者 HTTPS；帳戶、發行 Token、備份、GC 與修復留給 `ragctl`／`ragd`。 |
| [`httpapi`](../../nas_server/internal/httpapi/metadata.go) 在使用端定義 `RepoStore` 等小介面；[協調器](../../nas_server/internal/transfer/coordinator_linux.go) 管理併發和取消；[儲存層](../../nas_server/internal/storage/sqlite.go) 持有資料庫。 | HTTP 編解碼、跨請求流程、檔案系統和本機進度各有一個負責的套件。沿用 `context.Context`、顯式建構與依賴注入；網路 I/O 不佔用 SQLite 寫入交易。 |
| [倉庫](../../nas_server/internal/repository/repository.go)和[工作階段](../../nas_server/internal/transaction/types.go)有明確型別；[物件格式](../../nas_server/pkg/objectfmt/objectfmt.go)、[分塊規格](../../nas_server/pkg/chunking/profile.go)、API 與 SQLite schema 分別演進。 | 共用公開的純 Go 分塊與物件套件。用戶端自行定義 v1 傳輸結構及本機 schema，逐項核對能力，不引用服務端 `internal`、`pkg/adminapi` 或資料表。 |
| [預留](../../nas_server/internal/storage/push_reserve.go)與[提交](../../nas_server/internal/storage/push_finalize.go)分開。服務端驗證、落盤，再於同一交易比對舊 HEAD、寫入新版本及結算。 | 傳輸前保存可重播的輸入；只在確認提交或完整套用快照後更新本機基準。`quota` 是當下讀值，真正的容量決策由 `reserve` 作出。 |
| [`ragctl` 入口](../../nas_server/cmd/ragctl/main.go)精簡；[CLI](../../nas_server/internal/cli/root.go) 集中處理輸出和退出碼。[HTTP 錯誤映射](../../nas_server/internal/httpapi/push.go)區分錯誤碼與人讀訊息。 | Cobra 處理命令列；業務層回傳型別化結果與錯誤。只有輸出邊界負責翻譯、遮蔽敏感值及決定退出碼。 |

**命名與版本。** 模組 `rag.local/client`，Go 基線跟隨 [server 的 go.mod](../../nas_server/go.mod)（1.23.0）。以 `require rag.local/nas v0.0.0` 和 `replace rag.local/nas => ../nas_server` 引用同一份原始碼；在 `nas_client/` 可獨立執行 Go 命令，建置時需同層 `nas_server/`。無須改動服務端模組或建立全域 `go.work`。只匯入 `rag.local/nas/pkg/chunking` 與 `rag.local/nas/pkg/objectfmt`。

套件名用小寫名詞，檔名採 `push.go`、`push_manifest.go`、`lock_linux.go` 形式；公開名稱如 `New`、`RepoID`、`BaseHead`、`ExpiresNS`、`ErrDirty`。JSON／TOML 鍵與錯誤碼用 `snake_case`，多字旗標用 `--kebab-case`，協議狀態保留大寫。對外函式說明資源歸屬及重試條件；可取消的操作以 `ctx` 為首參數。

## 2. 模組與介面邊界

```mermaid
flowchart LR
    Main[cmd/rag] --> CLI[cli]
    CLI --> Config[config]
    CLI --> Lang[i18n]
    CLI --> Transfer[transfer.Coordinator]
    CLI -->|單次查詢或操作| Remote[remote.Client]
    Transfer -->|倉庫與工作階段介面| Remote
    Transfer -->|基準與進度| State[state.Store]
    Transfer -->|掃描與套用| Tree[worktree]
    Transfer -->|建構與驗證| Snapshot[snapshot]
    Snapshot --> Format[pkg/chunking + pkg/objectfmt]
    Remote -->|HTTPS /api/v1| Daemon[ragd]
```

圖中箭頭表示呼叫方向。`protocol` 是共用的 v1 資料型別；`cli` 在命令執行時組裝依賴，`transfer` 只依賴自己消費的介面。純查詢與單次操作直接使用 `remote`，多步驟、需要恢復的操作交給 `transfer`。

| 模組 | 責任及介面 |
| --- | --- |
| `cmd/rag`、`internal/cli` | `main` 傳入參數及輸出流並回傳退出碼。`cli.Run` 建立 Cobra 命令樹，驗證旗標、確認破壞性操作，按需開啟依賴。`--help`、設定驗證及本機 `status` 可離線使用。 |
| `internal/config`、`internal/i18n` | 前者解析有大小限制的 TOML、驗證 URL 和憑證來源；後者載入內嵌語系與具名參數樣板。兩者不發 HTTP 請求。 |
| `internal/protocol` | 定義 `Capabilities`、`Repo`、`Quota`、`Session`、`Descriptor`、各分頁與請求。`APIError` 保留遠端錯誤的機器可讀欄位，供 `transfer` 分類，不引入 HTTP 客戶端或本機狀態。 |
| `internal/remote` | 每個方法對應一次 HTTP 交換。組裝路徑、Bearer、語言及超時，檢查狀態碼、回傳識別碼與大小。`Upload` 消費指定長度的 `io.Reader`；`Download` 回傳已檢查標頭的串流，由呼叫端關閉。禁止在底層一律重送。 |
| `internal/transfer` | 執行 `Init`、`Status`、`Push`、`Pull`、`Restore`、`Resume`、`Abort`。按使用情境定義 `Pushes`、`Pulls`、`Histories` 及進度讀寫介面；決定何時查狀態、續租、重試、更新基準。計時與等待可替換，便於測試過期及取消。 |
| `internal/snapshot` | 消費目錄項與檔案串流，產生有序物件及 Block 位置；經小型索引介面逐筆寫入或查找。負責清單切片、摘要、物件圖完整性及深度檢查。無 HTTP、SQL、命令列或實際目的路徑。 |
| `internal/worktree` | 負責根目錄約束、走訪、按位置重讀 Block、暫存還原、權限與時間、切換及回滾。以相對路徑和已驗證的物件操作檔案；不判斷遠端 HEAD。 |
| `internal/state`、`migrations` | 以本機 SQLite 實作基準、工作階段日誌與物件索引。管理工作區鎖、schema 升級及已完成任務的清理；提供短交易方法，不向上暴露 SQL。 |

例如 `Pushes` 只需建立、查詢、續租、取消、送分片、預留、查缺、上傳及提交。Mock 可令 `Finalize` 回應遺失，驗證協調器接著查詢原工作階段；測 HTTP 編碼時則單獨以本機 TLS 測試伺服器替換 `ragd`。不設包含所有功能的大介面。

## 3. 目標倉庫目錄樹

以下展開用戶端的預計原始碼與測試位置；現有服務端只列出邊界。第二階段起隨功能建立檔案，不先放空套件或佔位檔。

```text
research-archive-git/
├── .gitignore
├── nas_server/                         # 既有服務端，獨立 Go 模組
│   ├── go.mod, go.sum
│   ├── cmd/{ragd,ragctl}/
│   ├── internal/
│   ├── migrations/
│   └── pkg/{adminapi,chunking,objectfmt}/
└── nas_client/
    ├── README.md                       # 安裝、命令、恢復範例
    ├── go.mod
    ├── go.sum
    ├── docs/
    │   └── CLIENT_ARCHITECTURE.md      # 本次設計稿
    ├── cmd/rag/
    │   └── main.go
    ├── internal/
    │   ├── cli/
    │   │   ├── root.go                 # Run、全域旗標、依賴組裝
    │   │   ├── repos.go                # capabilities、quota、repo
    │   │   ├── workspace.go            # init、status、clone、export
    │   │   ├── transfer.go             # push、pull、resume、abort
    │   │   ├── history.go              # log、prune、restore
    │   │   ├── language.go
    │   │   ├── output.go
    │   │   └── root_test.go
    │   ├── config/
    │   │   ├── config.go
    │   │   ├── credentials.go
    │   │   └── config_test.go
    │   ├── i18n/
    │   │   ├── language.go
    │   │   ├── catalog.go
    │   │   ├── catalog_test.go
    │   │   └── catalog/{en,zh-Hans,zh-Hant}/cli.json
    │   ├── protocol/
    │   │   ├── metadata.go
    │   │   ├── session.go
    │   │   ├── history.go
    │   │   └── errors.go
    │   ├── remote/
    │   │   ├── client.go               # TLS、請求、回應及大小上限
    │   │   ├── metadata.go
    │   │   ├── push.go
    │   │   ├── history.go              # Pull 與歷史端點
    │   │   ├── errors.go
    │   │   └── client_test.go
    │   ├── transfer/
    │   │   ├── coordinator.go
    │   │   ├── push.go
    │   │   ├── pull.go                 # clone、pull、export 共用流程
    │   │   ├── restore.go
    │   │   ├── session.go              # 續租、恢復、取消
    │   │   ├── retry.go
    │   │   └── coordinator_test.go
    │   ├── snapshot/
    │   │   ├── build.go
    │   │   ├── manifest.go
    │   │   ├── verify.go
    │   │   └── manifest_test.go
    │   ├── worktree/
    │   │   ├── scan.go
    │   │   ├── paths.go
    │   │   ├── checkout.go
    │   │   ├── recover.go
    │   │   └── checkout_test.go
    │   └── state/
    │       ├── sqlite.go
    │       ├── lock_linux.go
    │       ├── baseline.go
    │       ├── index.go
    │       ├── journal.go
    │       └── journal_test.go
    ├── migrations/
    │   ├── schema.go
    │   └── 001_workspace.sql
    └── tests/                          # 跨模組驗收，測試資料在 TempDir 產生
        ├── contract_test.go
        ├── roundtrip_linux_test.go
        └── recovery_linux_test.go
```

## 4. HTTPS v1 契約

每次請求使用 HTTPS、TLS 1.2 以上、驗證主機名稱及信任鏈，支援 HTTP/2 與 HTTP/1.1。以設定中的單一來源組裝 `/api/v1`，不跟隨重導向。每次附一個 `Authorization: Bearer …`，伺服器由 Token 決定帳戶。JSON 使用 UTF-8；Block 使用 `application/octet-stream`，關閉透明解壓縮以保留精確位元組和 Range 偏移。連線、回應標頭、單次傳輸及整體取消分開控制。

### 4.1 命令、端點與最小權限

下表涵蓋 22 條路徑、27 個方法與路徑組合，均相對 `/api/v1`。`R` = `repo:read`、`W` = `repo:write`、`L` = `profile:language`，三者各自授予。`{id}` 在 `/repos` 下是倉庫 ID，在 `/objects` 下是物件 ID。

| `rag` 用途 | HTTP 方法與路徑 | 權限 | 成功資料／行為 |
| --- | --- | --- | --- |
| `capabilities` | `GET /capabilities` | R 或 W | 版本、分塊參數、限制與傳輸開關 |
| `quota` | `GET /me/quota` | R 或 W | 帳戶的位元組與物件額度 |
| `language get` | `GET /me/language` | L | 帳戶偏好，可為 `null` |
| `language set / reset` | `PUT /me/language` | L | `language` 必填，傳 `null` 清除 |
| `repo list` | `GET /repos` | R | `repos`、`next_cursor` |
| `repo create` | `POST /repos` | W | 只送 `name`，201 回傳 `Repo` |
| `repo get`、工作區綁定 | `GET /repos/{id}` | R | `Repo`，包含 `owner` 和 `head` |
| `repo delete --confirm` | `DELETE /repos/{id}` | W | 影響範圍；保留本機檔案 |
| `repo head` | `GET /repos/{id}/head` | R | `head`，空倉庫為 `null` |
| Push 建立 | `POST /repos/{id}/pushes` | W | 201，`base_head`、`target`、`idempotency_key` 換取 `Session` |
| Push 查詢 | `GET /pushes/{sid}` | W | 進度和提交結果 |
| Push 取消 | `DELETE /pushes/{sid}` | W | 回讀實際狀態，處理取消與提交競爭 |
| Push 續租 | `POST /pushes/{sid}/renew` | W | 更新 `expires_ns` |
| 傳清單 | `PUT /pushes/{sid}/manifest/{part}` | W | JSON 陣列；核對回傳 `part` |
| 封存及預留 | `POST /pushes/{sid}/reserve` | W | 送 `parts`、`manifest_hash`，回傳 `Session` |
| 查缺 | `GET /pushes/{sid}/missing` | W | `missing`、`next_cursor` |
| 上傳 | `PUT /pushes/{sid}/objects/{id}` | W | 一個完整 Block，核對回傳 `id` |
| 提交 | `POST /pushes/{sid}/finalize` | W | 200 `COMMITTED`；亦處理 202 `VERIFYING` |
| `clone / pull / export` | `POST /repos/{id}/pulls` | R | 201，`{}` 選當時 HEAD；`commit` 可指定保留快照 |
| Pull 查詢 | `GET /pulls/{sid}` | R | 核對固定的 `target` |
| Pull 關閉 | `DELETE /pulls/{sid}` | R | 釋放讀取租約，正常關閉回 `ABORTED` |
| Pull 續租 | `POST /pulls/{sid}/renew` | R | 更新 `expires_ns` |
| 讀清單 | `GET /pulls/{sid}/manifest` | R | `objects`、`next_cursor`，含結構化物件內容 |
| 下載 | `GET /pulls/{sid}/objects/{id}` | R | 完整 200 或單一 Range 的 206 |
| `log` | `GET /repos/{id}/commits` | R | `commits`、`next_cursor` |
| `prune --confirm` | `DELETE /repos/{id}/commits/{commit}` | W | 回傳 `retained=false` 的記錄，拒絕清理 HEAD |
| `restore --confirm` | `POST /repos/{id}/restore` | W | 送 `commit`、`base_head`、`idempotency_key`，200 回傳新提交的 `Session` |

單次端點與完整命令的權限不同。例如 Push 端點只需 W，首版 `rag push` 還會讀倉庫核實作者和基準，因此要求 R + W。`language` 直接使用 L，避免只有 L 的憑證因額外查詢 `capabilities` 而被拒。刪庫、清理及還原須指定確切 ID 並明確確認；確認由 CLI 處理，請求只送上表欄位。

### 4.2 資料結構與限制

| 類型 | v1 欄位和檢查 |
| --- | --- |
| `Repo`、`Quota` | `id` 為 32 位小寫十六進位；`name` 大小寫有別，符合 `[A-Za-z0-9][A-Za-z0-9_.-]{0,63}`；`owner` 是 Commit 作者來源。`head` 可空。配額保留 `limit_bytes`、`used_bytes`、`reserved_bytes`、`available_bytes`、`max_objects`（可空）、`used_objects`、`reserved_objects`。 |
| `Session` | `id` 由服務端簽發，視為不透明單一路徑段；`repo_id`、`operation`、`base_head`、`target`、`state`、`created_ns`、`expires_ns`、`result`、`failure`。驗證回應符合原請求；允許 `base_head`、`result`、`failure` 為 `null`。 |
| `Descriptor` | `id`、`kind`、`size`；1 = Block，省略 `payload`。2 = File、3 = Tree、4 = Commit，附規範二進位內容的標準補位 Base64；`size` 是解碼後長度。 |
| `CommitRecord` | `id`、`parent`（可空）、`root`、`author`、`time_ns`、`message`、`summary`、`retained`。保留 `summary` 的擴充欄位，只有保留中的快照可新開 Pull 或 Restore。 |
| 分頁 | `limit` 預設 100，最大 256。原樣回送 `next_cursor`，直至 `null`；防止游標循環。倉庫、缺塊和 Pull 清單從游標**之後**讀；歷史從游標**本身**沿父鏈往前讀。清單頁受內容大小限制，短頁也可能有下一頁。 |

JSON 的必填可空欄位須區分缺鍵、`null` 和值；請求不送未定義或重複欄位。時間為 Unix 奈秒，長度、配額及時間用整數，動態資料用 `json.RawMessage` 或 `UseNumber` 保留精度。物件 ID 用 `objectfmt.ID`，文字形式為 64 位小寫十六進位。

進入傳輸、歷史操作或恢復前，讀取 [Capabilities](../../nas_server/internal/httpapi/metadata.go)。要求 `protocol_version=1`、`object_format_version=1` 及相容的 `chunking`；`transfers_enabled=false` 時仍可進行倉庫中繼資料操作。未知版本、分塊參數不符或不安全的上限要在寫入前報錯。以下為[當前限制](../../nas_server/internal/transaction/types.go)，執行時同時遵守服務端公布值和本機上限：

- 小型控制請求 4 KiB；清單每片至多 8 MiB、8,192 個描述、總計 4,096 片。另按[實作的引用數限制](../../nas_server/internal/storage/push_manifest.go)每片至多 131,072 條引用。`max_snapshot_objects` 為 1,048,576 單位，每個唯一物件計一，Tree 每項再計一。
- 帳戶的有效工作階段共用 16 個名額，暫存的結構化內容共用 256 MiB；租期 1,800 秒。首版每工作區一次一個修改流程，預設兩條 Block 串流並行。逐頁檢查、逐片落盤，拒絕超上限的回應；Pull 單頁原始中繼資料可達 4 MiB，JSON 限額須容納 Base64 和欄位開銷。
- [FastCDC](../../nas_server/pkg/chunking/scan.go) 使用 `fastcdc-rag-v1`：空檔零塊，非空且不超過 256 KiB 用一塊，大檔以最小 256 KiB、目標 1 MiB、最大 4 MiB 切分。`Scan` 回呼中的緩衝區會重用，當場計算 ID 及記錄位置，禁止把借用的切片排入非同步佇列。
- 物件 ID 是 `SHA256("rag-object" || 0x00 || 0x01 || kind:u8 || size:u64be || payload)`。直接呼叫 `objectfmt` 編解碼及驗證；File 保留有序 Block ID 與長度，Tree 依 UTF-8 位元組嚴格排序，兩者保留 `0777` 權限位及 mtime。每個結構化物件最多 4 MiB，單一 File／Tree 最多 65,536 項，Tree 深度至多 256。Commit 有零或一個父版本，訊息至多 4,096 UTF-8 位元組。

## 5. 工作區與傳輸流程

**本機狀態。** 首個驗收平台為本機 Linux／WSL2 的 Linux 檔案系統。沿用 `go-sqlite3`、WAL 和 `synchronous=FULL`，需要 CGO。清單可達百萬個物件單位，索引和待重送分片逐批寫入本機資料庫，記憶體用量由每頁、每片和並行串流的上限控制。每個工作區以正規化根路徑的摘要定位私有目錄 `$XDG_STATE_HOME/rag/workspaces/<key>/`（預設在 `~/.local/state/`），核對原路徑後取得排他鎖。`state.db`、暫存塊和清單放在掃描根之外。切換目錄所需的暫存樹與舊樹放在目標的同層，以便同一檔案系統內重新命名。

| 本機資料 | 內容與失效規則 |
| --- | --- |
| 綁定與基準 | 記錄 schema 版本、工作根、HTTPS 來源、`owner`、`repo_id`、最後成功同步的 `base_head`、根 Tree 及路徑索引。綁定以 ID 為準；同名重建、來源改變或帳戶不符時停止，禁止自動改綁。 |
| 操作日誌 | 在首次可能改變遠端的 Push／Restore 請求前，持久化操作、原請求、隨機冪等鍵、目標或來源 Commit。取得 `sid` 後補記租約、階段與結果。保留清單分片的精確位元組、摘要、物件位置與下載進度；完成或確認取消後回收。 |
| 索引和暫存 | 以物件 ID 查找 `(相對路徑, offset, length)` 或已驗證的暫存塊。重用前重新校驗型別、長度及摘要。索引可從資料重建；缺失的操作日誌不得憑猜測生成提交。 |

### 5.1 綁定與 Push

1. `rag init <repo-id> <dir>` 用於把本機資料綁定到空倉庫，基準為 `null`。已有遠端內容時用 `rag clone <repo-id> <dir>` 建立新目錄；空倉庫只建立空工作區。`rag status` 比較本機與已記錄的基準，區分新增、修改和刪除。
2. `rag push -m …` 鎖定工作區，先核對 Token 所見倉庫的 `owner`、ID、HEAD 和本機基準。若本機從 A 開始修改，而遠端已到 B，停止並列出兩個版本。**`base_head` 仍是 A**；直接改用 B 會讓舊工作區的完整快照覆蓋 B 的修改。使用者可另行 Clone，再手動套入修改。
3. 由下而上掃描，先建 Block／File，再建 Tree 和 Commit。初次為零父版本，以後唯一父版本為 `base_head`。固定作者、時間和訊息；根 Tree 未變則回報無變更。掃描前後核對檔案，重新開啟供上傳時再驗證，偵測到來源改動即中止該次傳輸，不拼接兩次掃描。
4. 建立完整目標快照清單，每個 ID 只出現一次，包括已去重的 Block。從 Commit 的 `Root` 走訪，父 Commit 只記在 Commit 內容中，不把祖先列入清單。分片由 0 起，按編碼後大小、描述數和引用數分割，保存每片 HTTP 本文。`manifest_hash` 是 `SHA256("rag-push-manifest-v1" || 0x00 || SHA256(part0) || … || SHA256(partN-1))`，內層用 32 個原始位元組，最外層送小寫十六進位。重送時連空白也須相同。
5. 建立 Push，依序上傳分片並 `reserve`。只上傳 `missing` 指定、且屬本次清單的完整 Block；中斷後重新查缺。收齊上傳結果，停止並等待同一工作階段的續租和上傳請求結束，再 `finalize`。沒有缺塊也須提交。
6. 確認 `operation=push`、`state=COMMITTED` 且 `result=target` 才以一筆本機交易更新基準並結束日誌。採用該次快照，保留傳輸期間新產生的本機修改供下次 `status` 顯示。崩潰後以同一工作階段補記結果。

### 5.2 Clone、Pull 與歷史下載

1. Clone 要求新目的地；`rag pull <dir>` 先檢查工作區綁定與本機內容，有未同步變更就停止。`rag export <repo-id> <commit> <dir>` 下載歷史到新位置，不改工作區基準或遠端 HEAD。
2. 以 `POST /repos/{id}/pulls` 固定快照，記住回傳的 `sid`、`target` 和到期時間。隨後只讀這個租約；遠端 HEAD 前進或舊快照被清理，既有有效租約仍可繼續讀取。從空倉庫讀不到快照時重新核對倉庫，避免把 404 當空目錄套用。
3. 逐頁寫入索引，驗證目標 Commit、完整引用、型別、大小、ID、深度與可達性。以 File 的順序重組內容；重用已驗證的本機 Block，其餘才下載。單一物件只存一份索引；共用子樹須在每個實際路徑還原。預檢展開後的檔案數、大小和可用空間，防止共用子樹讓展開量超出本機預算。
4. 續傳只送單一 `Range: bytes=<offset>-`。檢查 206、`Content-Range`、`Content-Length` 及帶引號的物件 `ETag` 才追加。收到 200 從頭寫；416 先核對已存內容，無法驗證就捨棄片段重抓。整塊完成後重算帶型別的摘要；短讀、錯誤型別或雜湊不符皆不得發佈。
5. 在私有暫存樹寫檔並同步，目錄權限和時間最後設定。發佈前再次檢查本機變更。Clone／Export 以不覆蓋方式移入新位置；Pull 依序記錄切換意圖、舊樹移至備份、新樹移入、基準更新。每步同步父目錄。兩次改名有中間狀態，啟動時依日誌與實際目錄恢復或回滾；遇到未知內容保留雙方並停止。僅在確認新樹與基準一致、舊樹未被修改後清理備份。
6. 完成後關閉 Pull；關閉回應遺失時記錄待清理租約，不撤銷已驗證的本機結果。傳輸被暫停則保留續傳所需資料。

**整樹切換的取捨。** 網路只需傳缺塊，本機仍需同時容納舊樹、新樹及暫存塊。首版要求在工作區外執行目錄切換，下載前檢查父目錄可寫、能在同一檔案系統改名、目標及子目錄沒有掛載點且空間足夠。條件不符時停止，保留原目錄。

**路徑邊界。** 只接受普通檔和目錄。逐段驗證名稱並限制操作於已開啟的根目錄內，拒絕 `.`、`..`、分隔符、NUL、符號連結、特殊檔案與目標檔案系統上的名稱碰撞。掃描範圍含隱藏檔，若涵蓋憑證、狀態或其他受管工作區則拒絕。Git 的 `.gitignore` 不參與 NAS 快照選檔。原生 Windows 的大小寫、保留名稱、重解析點、時間精度、權限與目錄切換要另作本機驗收。

### 5.3 歷史、斷線與結果判定

- `log` 依父鏈由新到舊列出，`prune` 只清理指定非 HEAD 快照的內容，記錄永久保留。[Restore](../../nas_server/internal/storage/restore_linux.go) 以當前基準和來源 Commit 追加一個新 Commit；成功的 `target/result` 是新 ID。還原後提示執行 Pull，本機檔案和基準在 Pull 成功時才一同更新。
- Push／Restore 每次新意圖產生一把 `[A-Za-z0-9_.-]{1,128}` 冪等鍵，限相同帳戶、倉庫、操作及原請求使用。建立 Push 回應遺失就用原鍵和原請求重送；Restore 同樣重播原 POST，v1 沒有獨立 Restore 查詢路由。建立倉庫和建立 Pull 都沒有此鍵；回應不明時先核對，禁止自動連續建立。已知 Pull 租約失效後只可針對原 `target` 重開，若快照已清理就停止。
- `rag resume` 優先完成本機切換的恢復。已取得 `sid` 的 Push／Pull 先查原工作階段；Push 按下表處理，Pull 僅在 `RESERVED` 且租約仍有效時續讀固定的 `target`。租期約過半時由單一計時器續租，依回應修正期限。中斷訊號取消本機 I/O 並保留進度；明確 `rag abort` 才停止在途請求並取消 Push／Pull。服務端已提交時以原結果為準。

| Push 狀態 | 恢復動作 |
| --- | --- |
| `CREATED` | 按原位元組重送未確認分片，重播同一份封存摘要。 |
| `RESERVED`、`UPLOADING` | 從頭分頁查缺，補足缺塊後再提交。 |
| `VERIFYING` 或收到 202 | 有限期輪詢原工作階段。目前儲存層同步驗證；服務重啟可能回到 `UPLOADING`，依最新狀態重走查缺。 |
| `COMMITTED` | 核實結果、冪等補記本機基準；即使 HEAD 已再前進，也不重建 Commit。 |
| `FAILED`、`ABORTED`、`EXPIRED` | 停止原操作並顯示原因。新一輪 Push 須重新核對基準並使用新鍵。未知狀態或結果不一致時保留日誌，禁止推進基準。 |

## 6. 設定、錯誤與輸出

個人 TOML 放在 `os.UserConfigDir()/rag/config.toml`。依「顯式旗標 → 個人設定 → 預設」解析具名來源、HTTPS 位址、選用 CA、憑證檔位置和傳輸上限。Token 從綁定該來源的使用者私有檔讀取，驗證擁有者及權限。工作目錄無權指定來源或讀取憑證。明文 Token 不進入旗標、TOML、資料庫、日誌、錯誤或 Git；日誌僅記操作、階段、狀態碼和安全的計數值。

本機語言依 `--language` → `RAG_LANGUAGE` → 個人設定 → 系統語系 → `zh-Hant`；提供 `zh-Hant`、`zh-Hans`、`en`。明確的裝置偏好用 `Accept-Language` 傳送，未指定則讓服務端採帳戶偏好或英文，依 `Content-Language` 識別實際訊息。改變本次語言不寫帳戶。命令、JSON 欄位、錯誤碼和物件內容保持原值。

遠端成功回應直接解碼對應結構；失敗是頂層 `{code,message,retryable,details}`，`details` 可為 `null`。`remote` 保存 HTTP 狀態、`Retry-After` 和結構化細節，辨別傳輸中斷與協議拒絕。內部用 `Err…`、具型別錯誤、`%w`、`errors.Is/As` 傳遞原因。決策依代碼與狀態，不解析翻譯文字。CLI 文字模式結果到 stdout、診斷到 stderr；`--json` 只在 stdout 輸出一份 `{ok,data,error}`，保留可公開的結構化資訊，不混入進度文字。

| 情況 | 處理方式 | 退出碼 |
| --- | --- | --- |
| 成功 | 回報明確結果；提交時含 Commit ID | 0 |
| 本機 I/O、完整性失敗、無法辨認的回應、404 | 保留可恢復進度；404 回報資源不可用，不猜測其他帳戶的存在 | 1 |
| 參數／設定錯誤、400、413 | 顯示欄位與限制；本機可判定者在送出前攔截 | 2 |
| 401、403 | 指出憑證或權限問題；`required_scopes` 有值時列出 | 3 |
| `head_conflict`、`conflict`、`repo_exists`、`incomplete`、本機有未保存變更 | 停止盲目重試。列出基準與可得的最新 HEAD；缺件時先查狀態與清單 | 4 |
| 507 `quota_exceeded`／`insufficient_storage` | 分別提示帳戶缺額或設備空間；有可取消的預留時提供 `abort`，不自動刪除歷史 | 4 |
| 409 `busy`、408、503 `maintenance`／`busy`、可重試的 5xx、網路中斷 | 先判斷操作能否安全重播。已收拒絕須 `retryable=true`，遵守 `Retry-After`，採有抖動的指數退避，受次數、租期和命令期限約束。逾時且結果不明先查證 | 5（仍未完成時） |

**與目前實作的相容點。** [HEAD 衝突](../../nas_server/internal/storage/push_finalize.go)和 Restore 使用 `details.head`；[預留失敗](../../nas_server/internal/storage/push_reserve.go)使用 `shortage_bytes`、`shortage_objects`，而[寫入失敗](../../nas_server/internal/storage/upload_linux.go)可能只有 `requested_bytes`。本機 OpenAPI 個別範例寫成 `current_head`、`short_bytes`。以實際欄位為準，缺值時顯示錯誤碼與可用細節，勿把請求量當缺額。

## 7. 本機驗收與版本控制

本機查閱的 `nas_server/api/remote.yaml`、`nas_server/docs/` 及 `nas_server/tests/` 目前由根目錄規則排除。上方連結指向 Git 追蹤的實作；可從 [HTTP 路由](../../nas_server/internal/httpapi/metadata.go)、[Push](../../nas_server/internal/httpapi/push.go)、[Pull 與歷史](../../nas_server/internal/httpapi/history.go)、[刪庫](../../nas_server/internal/httpapi/lifecycle.go)、[帳戶語言](../../nas_server/internal/httpapi/profile.go) 及[授權](../../nas_server/internal/auth/tokens.go)追溯契約。後續用戶端測試要能從乾淨的 Git checkout 執行，測試夾具不依賴上述本機文件。

| 里程碑 | 本機驗收條件 |
| --- | --- |
| 本次：設計核對 | 已比對 27 項 HTTP 操作；臨時 Go 模組在 Linux／Windows amd64 目標下以 `go list -deps` 解析兩個共用套件，除這兩個套件外只需標準庫。這項檢查範圍限於共用套件。 |
| 下一步：CLI 與 HTTPS | 離線說明、設定、語系、遮蔽、退出碼。`httptest.NewTLSServer` 驗證 TLS、重導向拒絕、唯語言權限、分頁、未知版本、停用傳輸和錯誤分類。 |
| 快照與 Push | 固定向量核對 ID、分片和摘要；空檔、重複塊、來源變動、超限、507、HEAD 競爭；模擬斷線及 202，重播後僅有一次提交。 |
| Clone、Pull、歷史與恢復 | 本機 `ragd` 往返比較檔案和中繼資料，測 206／416、短讀、錯誤雜湊、路徑越界、本機修改、切換中斷、續租、清理與還原；失敗時原資料仍可找回。 |

在有既有 `nas_server/tests/` 和 Go 依賴快取的本機 Linux／WSL2 環境，可從倉庫根目錄重跑本次通過的 10 項服務端基準測試：

```bash
cd nas_server
GOWORK=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOVCS='*:off' \
  go test -mod=readonly -count=1 -timeout=90s -v \
  -run '^Test(ObjectFormatGoldenVectors|ChunkProfileVectors|ChunkBoundariesIgnoreReadSplits|RemoteRepositories|RemotePush|RemotePullHistory|RemoteAdminLifecycle|LanguageProfileContract|LanguageRemoteErrors|LanguageRemotePreAuthRefusals)$' ./tests
```

測試只用 Mock、回環介面和臨時目錄。整合測試由測試程序從同一 checkout 建置 `ragd`、`ragctl`，生成一次性憑證、帳戶、Token、資料卷、SQLite 及 socket，綁定 `127.0.0.1:0`。測試程序用 `ragctl` 準備夾具，`rag` 只走 HTTPS。隔離設定和代理，拒絕非回環目的地，結束時清理程序與資料。全程不連遠端 NAS、不部署。

根 `.gitignore` 採預設排除、精確放行。本次僅新增本文件的例外。開始實作時，按目錄放行模組檔、Go 原始碼、遷移、語系及測試**原始碼**，在現有 `*_test.go`／`tests/` 排除規則後限定 `nas_client/`。持續排除建置與測試產物、覆蓋率、快取、工作區資料庫及 WAL、暫存樹、私鑰、Token 和個人設定。每個可驗收節點用 `git check-ignore`、`git diff --cached --check` 和本機測試核對，再獨立 commit、push 到指定 GitHub 倉庫，保留逐步回撤的邊界。
