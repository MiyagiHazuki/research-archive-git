# rag

[專案首頁](../README.zh-Hant.md) · [設定範例](rag.example.toml) · [伺服器](../nas_server/README.md) · [架構設計](docs/CLIENT_ARCHITECTURE.md)

Linux／WSL2 用戶端。可管理倉庫、上傳和下載快照、斷點續傳。

首次體驗可從倉庫根目錄執行 `make demo`。以下範例以 `nas_client/` 為工作目錄，需有同層 `nas_server/`、Go 1.23 以上、GCC 和 CGO。WSL 請將資料與 Token 放在 Linux 家目錄。目錄切換需要支援擴充屬性、`O_TMPFILE` 和 `renameat2` 的檔案系統，例如本機的 ext4。

```bash
go build -o ./bin/rag ./cmd/rag
./bin/rag --language zh-Hant --help
```

個人設定放在 `~/.config/rag/config.toml`，或用 `--config` 指定。以下是本機測試範例，連接埠要與本機 `ragd` 一致：

```toml
language = "zh-Hant"
[remotes.local]
url = "https://127.0.0.1:8443"
token_file = "local.token"
ca_file = "local-ca.pem"
```

相對路徑以設定檔所在目錄為準。將 `ragctl` 簽發的 Token 單獨存成一行，放在 Linux 家目錄下，權限設為 `0600`。使用系統信任的憑證時可省略 `ca_file`。多個來源用 `--remote 名稱` 選擇。

```bash
./bin/rag config validate       # 離線檢查設定、Token 檔與 CA
./bin/rag capabilities
./bin/rag quota
./bin/rag --json repo list
./bin/rag repo --help
./bin/rag language --help
```

上傳需同時具有 `repo:read`、`repo:write`。將下列 ID 換成空倉庫的 ID。掃描包含隱藏檔，不讀取 Git 排除規則。

```bash
./bin/rag init ID ./data
./bin/rag status ./data
./bin/rag push ./data -m "第一版"
./bin/rag resume ./data        # 中斷後續傳
./bin/rag abort ./data         # 放棄未完成的傳輸
```

下載只需 `repo:read`。從工作區外執行 `pull`，有本機變更時會停止。更新前請保留新舊目錄和暫存塊的空間。

```bash
./bin/rag clone ID ./copy               # 目的地須不存在
./bin/rag pull ./copy                   # 取得最新版本
./bin/rag export ID COMMIT ./snapshot   # 另存歷史版本
```

`restore` 在伺服器追加一個版本；執行 `pull` 才會更新本機。若還原中斷，用 `resume` 查證原請求。`prune` 移除指定的舊快照，保留提交記錄。

```bash
./bin/rag log ID --limit 10
./bin/rag restore COMMIT ./copy --confirm
./bin/rag prune ID COMMIT --confirm
```

`--language` 只影響本次命令。`language set` 會更新帳戶偏好，需要 `profile:language` 權限。刪除倉庫必須提供完整 ID 和 `--confirm`。

本機驗收：準備好兩個 Go 模組的依賴快取及 GCC 後，執行 `GOPROXY=off GOWORK=off go test -mod=readonly ./...`。測試會自行啟動臨時回環服務並清理。
