![Research Archive Git — 研究資料版本管理](docs/assets/archive.svg)

<p align="center">
  <a href="README.md">English</a> ·
  <a href="#本機體驗">快速開始</a> ·
  <a href="nas_client/README.md">用戶端指令</a> ·
  <a href="nas_server/README.md">伺服器設定</a> ·
  <a href="CONTRIBUTING.md">參與開發</a>
</p>

**Research Archive Git** 讓你在自己的 Linux 伺服器保存研究資料的每個版本。每次快照都能還原整個目錄，`rag push` 只上傳伺服器缺少的資料塊。

例如，儀器原始檔旁邊有一份 CSV。當你在 CSV 加一筆讀數，兩個版本都會保留，原始檔只需存一份。同一帳戶下的私人倉庫也能共用相同的資料塊。

## 本機體驗

準備 Linux 或 WSL2、Go 1.23 以上、GCC、GNU Make、Python 3 和 OpenSSL。工作區請放在 ext4 等 Linux 檔案系統。首次建置需要下載 Go 依賴或已有本機快取。

```sh
git clone https://github.com/MiyagiHazuki/research-archive-git.git
cd research-archive-git
make demo
```

這會在 `127.0.0.1` 啟動臨時 HTTPS 服務，建立兩個版本、更新副本、另存第一版，再逐一核對內容。結束時自動清除臨時資料和憑證，不需要先準備 NAS。

實測範例中，原始檔有 **1 MiB**。第二次上傳只增加 **19 位元組**的配額用量，也就是新版 CSV 的大小。

## 使用自己的資料

`make build` 會在 `bin/` 產生三支程式。先完成[伺服器設定](nas_server/README.md)與[用戶端設定](nas_client/README.md)。以下假設已有 `./measurements` 目錄：

```sh
bin/rag config validate
bin/rag repo create measurements         # 將回傳的倉庫 ID 設為 REPO_ID
bin/rag init "$REPO_ID" ./measurements
bin/rag status ./measurements
bin/rag push ./measurements -m "第一次量測"
bin/rag log "$REPO_ID"
bin/rag clone "$REPO_ID" ./copy          # 目的地須不存在
```

- **傳輸中斷**：用 `bin/rag resume ./measurements` 接續。
- **取回舊版**：用 `bin/rag export "$REPO_ID" "$COMMIT_ID" ./recovered` 另存，不改變最新版本。
- **版本衝突**：本機有修改時，`pull` 會停止。遠端已有新版本時，`push` 會拒絕覆蓋。每個倉庫只有一條版本線，沒有自動合併。

掃描包含隱藏檔，且不套用 `.gitignore`。請使用專用資料目錄，把憑證放在目錄外。所有快照共用同一個資料卷，重要資料仍需獨立備份。

## 程式分工

| 程式 | 用途 | 參考 |
| --- | --- | --- |
| `rag` | 掃描、分塊、傳輸及還原檔案 | [指令](nas_client/README.md) · [架構](nas_client/docs/CLIENT_ARCHITECTURE.md) |
| `ragd` | 管理帳戶權限、配額、版本、SQLite 索引及資料塊 | [服務端架構](nas_server/INTENT.md) · [物件格式](nas_server/api/object-format-v1.md) |
| `ragctl` | 經本機 Unix socket 管理帳戶、憑證及維護任務 | [管理指南](nas_server/README.md) · [管理 API](nas_server/api/admin.yaml) |

指令借鏡 Git，檔案格式和[傳輸協議](nas_server/api/remote.yaml)由本專案定義。開發時執行 `make check` 即可完成格式、靜態檢查與本機測試。
