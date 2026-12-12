![Research Archive Git — 研究資料版本管理](docs/assets/archive.svg)

<p align="center">
  <a href="README.md">English</a> ·
  <a href="#用戶端指令-rag">用戶端</a> ·
  <a href="#管理端指令-ragctl">伺服器管理</a> ·
  <a href="#伺服器啟動-ragd">啟動服務</a> ·
  <a href="#常見錯誤">排錯</a>
</p>

> **交給 Agent 安裝** · [讀取 Skill](nas_client/skills/research-archive-git/SKILL.md) · [安裝伺服器](nas_client/skills/research-archive-git/references/server.md) · [連接用戶端](nas_client/skills/research-archive-git/references/client.md)
>
> 把下方提示詞貼給 Agent。它會在 NAS 安裝 `ragd`，再用 HTTPS 位址、公開憑證和裝置 Token 設定 `rag`。已有伺服器就直接連線。密碼和 Token 請勿貼進對話。

```text
請先執行 rag skill。若沒有這個指令，請讀取：
https://github.com/MiyagiHazuki/research-archive-git/blob/main/nas_client/skills/research-archive-git/SKILL.md
缺少主機、硬碟、網路或帳戶資訊時，請一次問我。已有 NAS 就沿用，
否則請安裝 ragd、設定開機自啟，並用指定資料盤儲存檔案。
接著設定這台電腦的用戶端，用臨時倉庫上傳、下載並比對檔案，只清除本次測試資料。
最後告訴我連線位址、剩餘容量和接下來可用的指令。不要顯示密碼或 Token。
```

> **已連線？** 可以直接說：「先執行 `rag --json config show` 和 `rag quota`，再把 `./measurements` 上傳到我的倉庫。」傳檔時由用戶端使用已儲存的裝置 Token。新建用戶或簽發 Token 仍需要伺服器管理權限。

## 新手指令大全

**第一次用，在專案根目錄輸入 `make demo`。** 它會在你的電腦上開一台臨時伺服器，存兩版資料，再取回第一版。你不需要先有 NAS 或 NAS 帳戶。

| 我想做什麼？ | 在哪裡做？ | 指令與教學 |
| --- | --- | --- |
| 先看存檔和取回舊版的效果 | 自己的電腦 | [`make demo`](#本機體驗) |
| 自己建伺服器、開帳戶、上傳第一個檔案 | 同一台電腦，分步練習 | [從零開始，跟著做](nas_server/README.md#local-walkthrough) |
| 上傳、下載、續傳、找舊版 | 放資料的電腦 | [`rag --help` · 用戶端](#用戶端指令-rag) |
| 開帳戶、改容量、發 Token、查備份 | 伺服器主機 | [`ragctl status` · 管理端](#管理端指令-ragctl) |
| 啟動服務、設定連線和資料盤 | 伺服器主機 | [`ragd --help` · 服務程式](#伺服器啟動-ragd) |
| 建置程式、測試、清理 | 專案根目錄 | [`make help` · 開發工具](#開發與測試-make) |

**Research Archive Git** 幫你把資料夾的每個版本存到自己的 Linux 伺服器。想像你有一份很大的儀器原始檔，旁邊是一份 CSV。只改 CSV 再上傳，兩個版本都能取回，原始檔只存一份。

## 本機體驗

準備 Linux 或 WSL2、Go 1.23 以上、GCC、GNU Make、Python 3 和 OpenSSL。工作區請放在 ext4 等 Linux 檔案系統。首次建置可能下載 Go 依賴和 `go.mod` 指定的修補版工具鏈。離線建置前請先快取兩者。已下載專案的人，可以直接在含有 `Makefile` 的目錄執行最後一行。

```sh
git clone https://github.com/MiyagiHazuki/research-archive-git.git
cd research-archive-git
make demo
```

`127.0.0.1` 指這台電腦。看到 `Verified the latest copy` 和 `Done.` 就成功了。示範結束會自動關閉服務，清除練習資料和憑證。要自己試下一條指令，請用[分步練習](nas_server/README.md#local-walkthrough)或連上自己的伺服器。

實測範例中，原始檔有 **1 MiB**。第二次上傳只增加 **19 位元組**的配額用量，也就是新版 CSV 的大小。

### 看懂範例

用 Linux 或 WSL2 的 Bash 終端。已經下載專案的人，從看得到 `Makefile` 的目錄開始。下面兩行會建置程式，並讓你在這個終端直接輸入 `rag`、`ragctl` 和 `ragd`。

```bash
make build
export PATH="$PWD/bin:$PATH"
```

要在終端查繁體中文說明，輸入 `rag --language zh-Hant --help` 或 `ragctl --language zh-Hant --help`。

**指令表是用來查的，請挑需要的那一列。** 表內的 `./data` 是目前位置下的 `data` 資料夾。路徑有空格時請加引號，例如 `rag status "./實驗 資料"`。

| 範例裡的字 | 要填什麼？ |
| --- | --- |
| `alice`、`measurements` | 範例帳戶和倉庫名稱。倉庫就像伺服器上的資料夾，會保存每次上傳的版本。 |
| `"$REPO"` | 倉庫 ID，從 `rag repo list` 複製完整 32 位。 |
| `"$COMMIT"` | 從 `rag log "$REPO"` 複製某一版開頭的 64 位 ID。`rag repo head` 顯示遠端最新版；`rag status` 的 HEAD 是本機上次同步的版本。 |
| `"$CURSOR"`、`"$NEXT"` | 上一頁末尾提供的下一頁起點。沒有顯示就已到最後一頁。 |

`$` 開頭代表 Bash 會代入你保存的值。例：先執行 `rag repo list`，再輸入 `read -rp '貼上倉庫 ID：' REPO`，貼上 ID 後按 Enter。接著就能原樣輸入 `rag repo get "$REPO"`。換終端要重新設定。也可以把整個 `"$REPO"` 直接換成完整 ID。

## 用戶端指令 rag

[連線](#連線和查容量) · [倉庫](#建立和查找倉庫) · [傳輸](#上傳下載和續傳) · [歷史](#找舊版和還原) · [語言](#帳戶語言)

在放資料的電腦操作。先向管理員取得 HTTPS 位址和 Token（像一把有權限的鑰匙），照[用戶端設定](nas_client/README.md#第一次設定)放好。下載需要 `repo:read`；上傳或還原要同時有 `repo:read` 和 `repo:write`。

**先判斷資料在哪裡。** 如果伺服器已有資料，執行 `rag repo list` 找 ID，然後用 `rag clone "$REPO" ./copy`。下面的第一次上傳只適用於本機已有資料、要開一個新倉庫的情況。

**第一次上傳**：先到資料夾的上層目錄。假設資料夾叫 `data`，還沒連到任何倉庫。請把 Token 和私鑰移到資料夾外。隱藏檔也會上傳，`.gitignore` 不會排除檔案。

```bash
rag config validate
rag capabilities
rag repo create measurements
```

建立成功會看到類似下面的輸出。`HEAD: -` 表示倉庫仍是空的。

```text
alice/measurements
ID: ecc6a924cd3ec6bfb1aef5a20e5c05a9
HEAD: -
```

執行下一行，貼上你自己畫面中 `ID:` 後的 32 個字元，再按 Enter。

```bash
read -rp '貼上倉庫 ID：' REPO
```

```bash
rag init "$REPO" ./data
rag status ./data
```

`status` 顯示本機變更，例如 `A  "sample.csv"` 表示新增了這個檔案。確認內容正確，再儲存第一版。

```bash
rag push ./data -m "第一次量測"
rag log "$REPO" --limit 5
```

看到新版本的 ID 和「第一次量測」，就已存好。下次改完檔案，只需再做 `status` 和 `push`。

### 連線和查容量

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 讓 Agent 讀取操作指南 | `rag skill` | 離線顯示 [Skill](nas_client/skills/research-archive-git/SKILL.md)。`rag skill server` 教你安裝伺服器，`rag skill client` 教你連線或更換 Token。 |
| Agent 會用哪個帳號？ | `rag --json config show` | 離線顯示伺服器和已登記的帳號、權限、到期時間。新設定放在 `~/.rag_nas/config.toml`。輸出不含 Token 或金鑰路徑。 |
| 設定檔能用嗎？ | `rag config validate` | 離線檢查網址、Token 檔和信任憑證。通過後再試下一行。 |
| 能連線、傳檔嗎？ | `rag capabilities` | 連上伺服器。看「資料傳輸」是否已啟用，以及每塊的大小上限。 |
| 我還能存多少？ | `rag quota` | 看已用、上傳中已預留、可用的位元組和物件數限制。 |

**通用選項**：`rag --config ./my.toml --remote local quota` 指定設定檔，並選用裡面的 `[remotes.local]`。`rag --language zh-Hant quota` 只改本次顯示。`rag --json quota` 輸出適合程式讀取的 JSON。`rag help push`、`rag push --help` 和 `rag push -h` 都能查用法。

### 建立和查找倉庫

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 開一個新倉庫 | `rag repo create measurements` | 建立名為 `measurements` 的私人空倉庫。記下回傳的 `ID`，`HEAD: -` 代表還沒有版本。 |
| 找回倉庫 ID | `rag repo list --limit 10` | 列出自己的倉庫。下一頁加 `--cursor "$CURSOR"`，使用上頁給的倉庫游標。 |
| 確認是哪個倉庫 | `rag repo get "$REPO"` | 顯示擁有者、名稱、ID 和最新版本。刪除前先核對這一行。 |
| 只看最新版本 | `rag repo head "$REPO"` | 查伺服器目前的完整版本 ID，不下載檔案。 |

名稱限 1–64 個英文字母、數字或 `. _ -`，開頭要是英文字母或數字。`repo list` 和 `log` 每頁預設 100 筆，可用 `--limit` 選 1–256 筆。兩種清單的游標分開使用。

### 上傳、下載和續傳

**大型專案可以這樣傳：** `rag push ./data --timeout 3h`。預設每次命令最多 **1 小時**，掃描、請求、重試和最後確認共用這段時間。想固定改成兩小時，在 `config.toml` 第一個區段之前加上 `timeout = "2h"`。命令列優先，時間要大於零並帶單位，例如 `45m`、`90m`、`2h30m`。參數也能放在命令前，例如 `rag --timeout 2h pull ./copy`。

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 本機已有資料 | `rag init "$REPO" ./data` | 讓現有資料夾對應到**空倉庫**。只登記關係，還沒上傳。 |
| 上傳前看差異 | `rag status ./data` | 離線和上次同步的版本比較。`A` 新增、`M` 修改、`D` 刪除。JSON 狀態 `PENDING` 表示上次操作未完成。 |
| 儲存一版 | `rag push ./data -m "Run 1"` | 上傳缺少的資料塊，記下新版本。`-m` 或 `--message` 是可省略的說明；沒變更就不新增版本。 |
| 第一次下載 | `rag clone "$REPO" ./copy` | 把最新版下載到**尚不存在**的資料夾，以後可在這份副本上傳和更新。 |
| 更新已有副本 | `rag pull ./copy` | 先離開 `copy`，從它的上層目錄執行。若有本機修改會停下；更新時需容納新舊目錄和暫存資料。 |
| 傳到一半中斷 | `rag resume ./data` | 指定原目錄續作。若中斷的是 `clone` 或 `export`，填原本的**目的地**。還原中斷也用這條確認結果。 |
| 放棄未完成傳輸 | `rag abort ./data` | 取消待處理的上傳或下載。已提交的版本不會被撤回；切換目錄或還原已開始時，依提示用 `resume`。 |

`status`、`push`、`resume`、`abort`、`restore` 可以省略工作區路徑，預設用目前目錄。`pull` 要明寫路徑。遇到中斷先用原路徑續傳，別移動工作區。

### 找舊版和還原

取回舊檔時，先執行 `rag log "$REPO"`，再用 `read -rp '貼上版本 ID：' COMMIT` 存好版本號碼。**想看舊版，選 `export`。想讓所有人下次更新時拿到舊內容，才選 `restore`。** 用戶端的三個 `--confirm` 操作都沒有 `--dry-run`。

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 找舊版本 ID | `rag log "$REPO" --limit 5` | 由新到舊列出版本。標為已清理的只剩記錄。下一頁加 `--cursor "$CURSOR"`，從該版本開始。 |
| 只想取回舊檔 | `rag export "$REPO" "$COMMIT" ./old` | 把舊版另存到不存在的 `old`。不改遠端、也不綁定新資料夾。只救一個檔案時，從這裡複製。 |
| 把整個倉庫還原 | `rag restore "$COMMIT" ./copy --confirm` | **更動遠端**。用舊內容新增一版，保留中間歷史。先確認 `copy` 跟上遠端，再還原；成功後執行 `rag pull ./copy`。 |
| 移除某一版的內容 | `rag prune "$REPO" "$COMMIT" --confirm` | **不可復原**。保留提交記錄，之後無法再下載這一版。不能清理目前的 HEAD。 |
| 刪除整個倉庫 | `rag repo delete "$REPO" --confirm` | **刪除遠端倉庫和可用快照**，中止相關傳輸。本機檔案仍在。要預覽影響，請找管理員。 |

### 帳戶語言

這三條都需要 `profile:language`。想讓本機的 `rag` 平常顯示繁體中文，在用戶端設定檔第一個方括號之前寫 `language = "zh-Hant"`。

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 查帳戶偏好 | `rag language get` | 查看伺服器記住的語言；可能顯示未設定。 |
| 設定繁體中文 | `rag language set zh-Hant` | 把帳戶偏好存為繁體中文。可改用 `en` 或 `zh-Hans`。 |
| 清除偏好 | `rag language reset` | 清除該帳戶的語言選擇。本機設定檔不變。 |

## 管理端指令 ragctl

[狀態](#檢查伺服器) · [帳戶](#帳戶和配額) · [Token](#簽發和撤銷-token) · [傳輸](#倉庫和傳輸) · [維護](#查驗回收和修復) · [備份](#備份和還原伺服器記錄) · [任務](#背景任務和操作記錄) · [語言](#管理工具的顯示語言)

在**運行 `ragd` 的 Linux 主機**上執行。`ragctl` 走本機管理通道（Unix socket），通常只有 `rag-admin` 群組成員能用。設定檔檢查和介面語言可離線操作。用戶端的 Token 不能代替管理員權限。

**看到 `--dry-run` 就是預覽。** 例如 `ragctl repo delete alice/measurements --dry-run` 會列出受影響的數量。對照擁有者、倉庫和數量後，確定要刪除才把 `--dry-run` 換成 `--confirm`。兩者只能選一個。沒有預覽選項的修改指令，執行後就會生效。

| 表中的變數 | 從哪裡找？ |
| --- | --- |
| `"$TOKEN_ID"` | `ragctl token list alice` 的公開 ID，不能填 Token 秘密值。 |
| `"$SID"` | `ragctl tx list` 的傳輸 ID。 |
| `"$JOB"` | 開始背景任務時回傳的 ID，也可用 `ragctl job list` 找。 |
| `"$BACKUP"` | `ragctl backup list` 列出的備份 ID。 |

例如要查背景任務，先執行 `read -rp '貼上任務 ID：' JOB`，貼好後再執行 `ragctl job inspect "$JOB"`。

### 檢查伺服器

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 設定寫對了嗎？ | `ragctl config validate --config nas_server/deployments/ragd.example.toml` | 離線檢查格式和參數。省略 `--config` 時讀 `/etc/ragd/ragd.toml`；若缺檔則檢查內建預設。 |
| 服務有在跑嗎？ | `ragctl status` | 看已運行多久、是否維護中、連線數和限制。 |
| 哪裡出了問題？ | `ragctl doctor` | 診斷資料卷、權限、資料庫和容量帳目。先看失敗的項目。 |
| 磁碟還剩多少？ | `ragctl storage stats` | 分開列出系統盤和資料盤的實際用量，包括暫存和待回收空間。 |

**通用選項**：管理入口預設是 `/run/ragd/admin.sock`。若服務用其他路徑，例如 `/tmp/lab/admin.sock`，就用 `ragctl --socket /tmp/lab/admin.sock status`。`ragctl --json status` 輸出 JSON。用 `ragctl help user create` 或 `ragctl user create --help` 查參數，`-h` 是短寫。

### 帳戶和配額

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 新增帳戶 | `ragctl user create alice --quota 10GiB` | 建立 NAS 帳戶 `alice`。容量必填。可加 `--max-objects 50000` 限制儲存物件數。 |
| 有哪些人？ | `ragctl user list` | 列出全部 NAS 帳戶。 |
| 查一個人 | `ragctl user inspect alice` | 看帳戶狀態、配額和倉庫數量。 |
| 查容量 | `ragctl quota show alice` | 看已用、預留和剩餘量。省略 `alice` 可查所有人。 |
| 調整上限 | `ragctl quota set alice --limit 20GiB` | **立即生效**。可加 `--max-objects 80000`；省略則保留原值。上限須至少容納已用加預留。 |
| 暫停使用 | `ragctl user disable alice --dry-run` | 預覽。換成 `--confirm` 會停用帳戶、中止傳輸並撤銷原有 Token，保留倉庫。 |
| 重新開通 | `ragctl user enable alice` | **立即生效**。舊 Token 仍失效，請重新簽發。 |
| 刪除帳戶 | `ragctl user delete alice --dry-run` | 預覽。換成 `--confirm` 會刪除該帳戶及其**所有倉庫**。 |

容量要用正整數。`10GB` 是 100 億位元組，`10GiB` 是 10,737,418,240 位元組。也接受純位元組數、`B`、`KB`、`MB`、`TB`、`KiB`、`MiB`、`TiB`。物件包含檔案資料塊及版本記錄等，一個檔案可能用掉多個物件。

### 簽發和撤銷 Token

每台裝置各發一把。`--scope` 必填，多項用逗號連接，不加空格。`repo:read` 可讀、`repo:write` 可寫、`profile:language` 管理帳戶語言。省略 `--expires` 時有效 30 天。自訂期限用 `30m`、`24h` 等正數時間。`--json` 也含秘密值，別把簽發結果貼到公開場合。

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 給一台裝置讀寫權 | `ragctl token issue alice --scope repo:read,repo:write --expires 24h` | 簽發一把有效 24 小時的鑰匙。**Token 明文只顯示一次**，請私下交給使用者。 |
| 找要停用的鑰匙 | `ragctl token list alice` | 查公開 ID、權限、到期日和狀態。看不到原本的秘密值。 |
| 裝置遺失或 Token 外洩 | `ragctl token revoke "$TOKEN_ID"` | 用上一行的**公開 ID** 撤銷，立即失效，不用 `--confirm`。 |

### 倉庫和傳輸

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 查某人的倉庫 | `ragctl repo list --user alice` | 列出 `alice` 的倉庫。省略 `--user alice` 查全部。 |
| 查倉庫細節 | `ragctl repo inspect alice/measurements` | 用「帳戶/倉庫名稱」查最新版本、各版本的統計資料。 |
| 刪除前估算影響 | `ragctl repo delete alice/measurements --dry-run` | 先核對影響數量。換成 `--confirm` 會按**帳戶/倉庫名稱**刪除。不要貼用戶端的 ID。 |
| 找正在上傳的任務 | `ragctl tx list --state UPLOADING` | `tx` 是一次傳輸的記錄。省略 `--state UPLOADING` 列出各種狀態，包括已完成的。 |
| 查一次傳輸 | `ragctl tx inspect "$SID"` | 用 `tx list` 的傳輸 ID 查目標版本、狀態和到期時間。 |
| 停止卡住的傳輸 | `ragctl tx abort "$SID" --dry-run` | 預覽。換成 `--confirm` 會中止仍活躍的傳輸並釋放預留。已提交的版本會保留。 |

可篩選的狀態：`CREATED` 已建立、`RESERVED` 已預留、`UPLOADING` 上傳中、`VERIFYING` 驗證中、`COMMITTED` 已提交、`ABORTED` 已取消、`EXPIRED` 已過期、`FAILED` 失敗。前四種是進行中的狀態。

### 查驗、回收和修復

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 檔案有沒有缺？ | `ragctl verify` | 快速核對索引和檔案是否存在。可加 `--user alice` 只查一人。 |
| 內容有沒有損壞？ | `ragctl verify --deep --user alice` | 啟動背景任務，重新計算 SHA-256 核對內容。省略 `--user alice` 就查全部。 |
| 能釋放多少磁碟？ | `ragctl gc run --dry-run` | 預覽可回收的資料塊。換成 `--confirm` 會在背景刪除已連續 24 小時無人使用且無備份保護的資料塊。 |
| 回收進度如何？ | `ragctl gc status` | 查最近一次回收的狀態和已釋放的空間。 |
| 容量帳目對不上 | `ragctl reconcile --dry-run` | 預覽差異。換成 `--confirm` 會暫停對外服務，重算配額並清理遺留暫存檔。 |

`gc` 會回收磁碟空間。舊版清理後，若其他快照、傳輸或備份仍需要同一份資料，就會繼續保留。

### 備份和還原伺服器記錄

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 建立中繼資料備份 | `ragctl backup meta` | 背景執行，預設存到資料卷。建立任務的 ID 也是備份 ID。 |
| 找備份 ID | `ragctl backup list --limit 10` | 由新到舊。`--limit` 可設 1–200，預設 100。翻頁加 `--after "$NEXT"`，填上頁回傳的 `next`。 |
| 備份檔還能讀嗎？ | `ragctl backup verify "$BACKUP"` | 檢查大小、雜湊、資料庫和引用清單，不替換資料。 |
| 預覽伺服器還原 | `ragctl backup restore "$BACKUP" --dry-run` | 只驗證並預覽。**換成 `--confirm` 會替換整台伺服器的中繼資料**、中止舊傳輸並撤銷舊 Token。 |

中繼資料是帳戶、索引和版本記錄。`backup meta` 會保護引用的資料塊，但檔案內容仍在原資料卷，請另做獨立備份。要指定備份位置，可用 `ragctl backup meta --dest /srv/rag-data/private-backups`。目錄需事先建立、由 `ragd` 帳戶擁有、僅該帳戶可存取，服務也要有寫入權限。

例如：`ragctl backup meta` 回傳任務 ID，先用 `ragctl job inspect "$JOB"` 查到 `done`，再用 `ragctl backup verify "$JOB"` 驗證。若正式還原，會另外產生還原任務 ID。

### 背景任務和操作記錄

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 還有哪些任務？ | `ragctl job list --state running` | 省略篩選可看最近任務。可選 `running` 執行中、`done` 完成、`failed` 失敗、`canceled` 已取消。 |
| 完成了嗎？ | `ragctl job inspect "$JOB"` | 查進度、耗時和錯誤。收到 ID 只表示已受理，看到 `done` 才是成功。 |
| 取消背景任務 | `ragctl job cancel "$JOB" --dry-run` | 預覽目前狀態。換成 `--confirm` 就會請求安全停止。再用 `job inspect` 確認結果。 |
| 誰做了什麼？ | `ragctl audit list --limit 20` | 列出最近的管理操作、時間和結果。`--limit` 可設 1–1000，預設 100。 |

要查特定時間以後的開戶記錄：`ragctl audit list --since 2025-01-01T00:00:00Z --action user.create --limit 20`。`Z` 表示 UTC 時間；所有可篩選動作見 `ragctl audit list --help`。

### 管理工具的顯示語言

這四條可離線使用，只影響目前使用者的 `ragctl`。`ragctl --language zh-Hant status` 只切換這一次。`en`、`zh-Hant`、`zh-Hans` 分別是英文、繁體中文、簡體中文。

| 我想做什麼 | 照著輸入 | 會發生什麼 |
| --- | --- | --- |
| 有哪些語言？ | `ragctl language list` | 列出可選語言和代碼。 |
| 為什麼顯示這個語言？ | `ragctl language get` | 查儲存值、本次語言和來源。 |
| 長期用繁體中文 | `ragctl language set zh-Hant` | 儲存到目前 Linux 使用者的管理工具設定。 |
| 恢復自動選擇 | `ragctl language reset` | 移除儲存的語言設定，重新依當次選項、環境變數或系統語系選擇。 |

## 伺服器啟動 ragd

`ragd` 是真正保管資料的程式。`ragctl status` 是詢問它是否在運作。只想存取資料的用戶不需要啟動 `ragd`。

**第一次在自己電腦練習**，請跟著[本機實作](nas_server/README.md#local-walkthrough)做。**已有設定檔的管理員**，先執行 `ragctl config validate --config /etc/ragd/ragd.toml`。確認成功且沒有另一個服務使用同一個資料庫，再用 `ragd --config /etc/ragd/ragd.toml` 前景啟動。保留這個終端，在另一個終端執行 `ragctl status`；前景服務可按 Ctrl+C 停止。

若已由 systemd 啟動服務，用 `systemctl status ragd` 查看狀態。不要另外啟動第二個 `ragd`。[範例設定](nas_server/deployments/ragd.example.toml)預設只啟用本機管理。要傳檔，還需要下表的 HTTPS 三項和資料卷兩項。

| 啟動參數範例 | 用途 |
| --- | --- |
| `--config /etc/ragd/ragd.toml` | 讀取設定檔。同名命令列參數優先；直接執行 `ragd` 時，請明確指定要讀的檔案。 |
| `--db /var/lib/ragd/metadata.sqlite` | SQLite 檔案，保存帳戶和版本記錄。請用私有目錄裡的絕對路徑。 |
| `--socket /run/ragd/admin.sock` | 本機管理入口。`ragctl` 要指向同一路徑。父目錄須已存在。 |
| `--admin-gid "$(id -g)"` | 範例用目前 Linux 群組管理練習服務。正式服務預設找 `rag-admin` 群組。 |
| `--https-listen 127.0.0.1:8443` | 只讓本機連線。若要其他電腦連入，請用它們能連到的伺服器位址，並一起指定下列兩項。 |
| `--tls-cert /etc/ragd/certs/server.pem` | HTTPS 憑證鏈，須涵蓋用戶端實際連線的主機名或 IP。 |
| `--tls-key /etc/ragd/certs/server.key` | 配對的私鑰。只讓服務帳戶讀取，切勿交給用戶端。 |
| `--data-dir /srv/rag-data` | 存放檔案內容的私有資料卷。和 `--volume-id` 一起設定，才能傳檔。 |
| `--volume-id "$VOL"` | `VOL` 要跟資料卷裡 `.rag-volume-v1-id` 的 32 位小寫十六進位識別碼一致。 |
| `--filesystem-uuid "$UUID"` | 選填。用實際檔案系統的 UUID 再核對磁碟，需有 udev 記錄。和 `VOL` 是兩個不同值。 |
| `--maintenance-bytes-per-second 8388608` | 限制背景維護讀寫速度，單位是位元組／秒。預設 8 MiB/s，允許 1–1073741824。 |
| `--backup-interval 24h` | 自動備份中繼資料的間隔。預設 24 小時，可設 `1h` 至 `8760h`。 |
| `-h, --help` | 列出參數和預設值，不啟動服務。 |

## 常見錯誤

想知道錯誤代碼，可在指令加 `--json`，例如 `rag --json status ./data`。失敗時看 `error.code`。

| 看到什麼 | 下一步 |
| --- | --- |
| `command not found` | 回到專案根目錄執行 `make build`，再執行 `export PATH="$PWD/bin:$PATH"`。 |
| `invalid_token_file` | 檢查檔案由自己擁有、只有一行 Token、權限為 `0600` 或唯讀的 `0400`，且沒有符號連結或硬連結。 |
| `insufficient_scope` | 請管理員簽發包含所需權限的新 Token。`repo:write` 沒有自動附帶 `repo:read`。 |
| `transfers_disabled` | 請管理員確認資料卷和識別碼設定。能列倉庫時，傳檔功能仍可能尚未開啟。 |
| `destination_exists` | `clone` 和 `export` 請換一個尚不存在的目的地。已綁定的副本要更新時用 `pull`。 |
| `local_changes` / `head_conflict` | 先保留原資料夾。用 `rag clone "$REPO" ./latest` 另取最新版，比對後複製要保留的修改，再執行 `rag push ./latest`。 |
| `timeout`（結束碼 5） | 先跑 `rag status ./data`。若顯示待處理，用原路徑執行 `rag resume ./data --timeout 3h`。最後的回應若遺失，伺服器可能已存好版本。 |
| `pending_transfer` / `restore_pending` | 先查 `rag status ./data`，用 `rag resume ./data` 確認進度。還原結果未明時不要重送新的還原指令。 |
| `quota_exceeded` / `insufficient_storage` | 前者用 `rag quota` 查帳戶限制；後者請管理員用 `ragctl storage stats` 看磁碟。 |
| `ragctl status` 連不上 | 核對 `ragd` 是否運行、`--socket` 是否相同，以及目前 Linux 帳戶是否屬於管理群組。 |

## 開發與測試 make

回到含有 `Makefile` 的專案根目錄。首次執行測試前先跑 `make deps`。

| 指令 | 用途 |
| --- | --- |
| `make help` | 列出常用建置指令。只輸入 `make` 也可以。 |
| `make deps` | 預先下載兩個 Go 模組的依賴，供離線測試使用。 |
| `make build` | 在專案的 `bin/` 產生三支程式。 |
| `make demo` | 用臨時服務練習兩次上傳、下載和取回舊版。 |
| `make fmt-check` | 列出需要整理格式的 Go 檔案，不改檔。 |
| `make vet` | 用 `go vet` 檢查可疑的程式寫法。 |
| `make security` | 驗證兩個模組的依賴，並用 `govulncheck` 線上核對已知安全公告。 |
| `make test` | 在本機跑兩個模組的測試，包含臨時服務的整合測試。 |
| `make check` | 依次做格式檢查、`vet` 和測試。提交程式前用這條。 |
| `make race` | 測試多個工作同時讀寫時會不會出錯。 |
| `make upload-bench` | 在本機用 3,770 個合成檔案量測上傳及伺服器各階段耗時。預留 4 GiB 空間。 |
| `make memory` | 並發上傳 16 份大型清單，量測伺服器記憶體峰值。需數百 MiB 暫存空間。 |
| `make clean` | 刪除 `bin/` 裡由這裡建置的三支程式，保留資料。 |

## 程式分工

| 程式 | 用途 | 參考 |
| --- | --- | --- |
| `rag` | 掃描、分塊、傳輸及還原檔案 | [指令](nas_client/README.md) · [架構](nas_client/docs/CLIENT_ARCHITECTURE.md) |
| `ragd` | 管理帳戶權限、配額、版本、SQLite 索引及資料塊 | [服務端架構](nas_server/INTENT.md) · [物件格式](nas_server/api/object-format-v1.md) |
| `ragctl` | 經本機 Unix socket 管理帳戶、憑證及維護任務 | [管理指南](nas_server/README.md) · [管理 API](nas_server/api/admin.yaml) |

指令借鏡 Git，檔案格式和[傳輸協議](nas_server/api/remote.yaml)由本專案定義。所有快照共用同一個資料卷，重要資料請另外做獨立備份。開發時執行 `make check` 即可完成格式、靜態檢查與本機測試。
