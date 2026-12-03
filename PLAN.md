# srpm-rebuild 開發規劃

> 目的：上傳 SRPM、選擇客戶的 OS 版本，自動在相同版本的乾淨容器內重編，
> 產出可直接裝在客戶舊環境的 RPM（解決官方 RPM 要求較新 openssl 等套件的問題）。

## 0. 前提與定位

| 項目 | 決定 |
|---|---|
| 使用者 | 單人使用，不做登入 |
| 執行位置 | 公司 Linux server 或開發筆電 WSL2，**可連外網** |
| 客戶端 | **不需要在客戶機上跑任何程式**；選定的 OS 小版本就是目標環境 |
| 形式 | 單一 Go binary，前端以 `embed` 打包；預設綁 `127.0.0.1:8080` |
| 容器引擎 | podman（優先，rootless）→ docker（備援），透過相容 Docker API 的 socket 操作 |
| 資料目錄 | `~/.srpm-rebuild/`（jobs、紀錄、設定 `config.yaml`） |

## 1. 支援的目標 OS（第一版）

| 選項 | 實際使用的 image | repo |
|---|---|---|
| CentOS 7.9 | `centos:7` | vault.centos.org |
| Rocky 8.x / 9.x | `rockylinux:<minor>` | dl.rockylinux.org/vault/rocky/<minor>（最新小版本則用正式 repo） |
| Alma 8.x / 9.x | `almalinux:<minor>` | vault.almalinux.org/<minor> |
| RHEL 8.x / 9.x | 對應相同小版本的 Rocky | 介面標示「RHEL 8.6（以 Rocky 8.6 編譯）」 |

## 2. 使用流程（Web）

1. **上傳與選擇**：SRPM、發行版 → 版本 → arch；進階選項（EPEL、nocheck、Release 後綴、define、with/without、額外相依 RPM 上傳）
2. **分析**（還不會開始編）：解析 SRPM 的 BuildRequires，與目標版本的 `dnf repoquery` 結果比對
   - ✅ 可滿足 / ⚠️ 版本不足（例：要求 `openssl-devel >= 3.0`，目標只有 1.1.1k）/ ❌ repo 找不到
   - 有問題的項目可勾選「放寬版本限制」或「移除」
3. **編譯與結果**：即時進度與 log → 安裝驗證 → 下載 RPM、新 SRPM、build.log、驗證報告

## 3. Base image：用到才建、建過保存

- 首次選某版本：拉官方 image → 改 repo → 裝 `rpm-build`、`dnf-plugins-core`/`yum-utils`、開 powertools/crb → commit 為 `srpm-rebuild/base:<os>-<minor>-<配方hash>`
- 配方改變 → hash 改變 → 自動重建
- 固定在 vault 的小版本內容不會再變，cache 永遠有效；「最新版」類型可設定 N 天自動重建或手動重建
- 同一個 base 有多個 job 同時需要時，對每個 image 加鎖，只建一次
- **空間管理**：管理頁列出 image（版本、大小、最後使用時間），可手動刪除；設定空間上限，超過時依 LRU 自動清理
- dnf 快取 volume（選配，預設關閉），一併納入空間上限
- job 目錄保留最近 N 筆或 N 天

## 4. 進度顯示

以 SSE 推送；關掉頁面再回來，會從當前狀態繼續顯示（job 在背景照跑）。

**準備 base image（首次）**

| 階段 | 進度來源 | 顯示 |
|---|---|---|
| 拉取 image | 容器 API 回傳的各 layer current/total bytes | 真實百分比 + MB/s |
| 設定 repo | — | 完成打勾 |
| 安裝編譯工具 | 解析 dnf `(n/總數) Installing` | 套件數百分比 + 目前套件名 |
| 儲存環境（commit） | — | 轉圈 + 已花時間 |

**重編 job**

| 階段 | 進度來源 | 顯示 |
|---|---|---|
| 安裝 BuildRequires | dnf `(n/總數)` | 百分比 |
| rpmbuild | log 中的 `%prep → %build → %install → %check → 打包` | 目前階段 + 已花時間；同套件編過時顯示「上次約 X 分鐘」作估算 |
| 安裝驗證 | — | 完成打勾 |

```
準備 Rocky 8.6 環境（首次）
 ✔ 拉取 image   ✔ 設定 repo   ● 安裝編譯工具   ○ 儲存環境
 [██████████████░░░░░░]  28 / 45 套件 · installing gcc-8.5.0

重編 openssh-9.9p1
 ✔ 安裝相依   ● rpmbuild：%build   ○ 安裝驗證
 [████████████▒▒▒▒▒▒▒▒]  3:12 / 上次約 6:00
 ▸ 展開即時 log
```

> 拉取 image 的 bytes 進度須走 API socket（CLI 在非 TTY 下的進度輸出難以解析）。

## 5. 環境檢測與安裝引導（啟動時）

服務啟動時自動執行檢測，也可單獨用 `srpm-rebuild doctor` 執行。
**檢測沒過時服務仍會啟動**，但首頁顯示「環境檢查」頁，編譯功能暫時停用；修好後按「重新檢查」即可，不用重啟服務。

### 5.1 檢測項目

| # | 檢查 | 方法 |
|---|---|---|
| 1 | 所在環境 | `/etc/os-release`；WSL 判斷：`WSL_DISTRO_NAME` 或 `/proc/version` 含 `microsoft`；是否啟用 systemd（`/run/systemd/system`） |
| 2 | podman 是否安裝、版本 | `podman version --format json`（建議 ≥ 4.0） |
| 3 | rootless 前置條件 | `/etc/subuid`、`/etc/subgid` 有目前使用者；`newuidmap` 存在 |
| 4 | API socket | 檢查 `$XDG_RUNTIME_DIR/podman/podman.sock`；不存在時由本服務自行啟動 `podman system service --time=0` 子行程（WSL 無 systemd 時也能用） |
| 5 | 備援：docker | `/var/run/docker.sock` 是否存在、目前使用者是否有權限（docker 群組） |
| 6 | 實際能跑容器 | 跑一個極小的測試容器（例如 `podman run --rm ... true`） |
| 7 | 網路 | 能否連到 registry（docker.io / quay.io）與 repo（dl.rockylinux.org、vault.centos.org、vault.almalinux.org）；偵測 `http(s)_proxy` 並沿用 |
| 8 | 磁碟空間 | 容器儲存區與資料目錄剩餘空間，低於門檻時警告 |

### 5.2 引導內容（依偵測到的系統給對應指令，介面附複製按鈕）

| 環境 | 安裝指令 |
|---|---|
| RHEL / Rocky / Alma 8、9 | `sudo dnf install -y podman` |
| Ubuntu 22.04+ / Debian 11+（含 WSL） | `sudo apt update && sudo apt install -y podman uidmap slirp4netns` |
| Ubuntu 20.04 | 官方 repo 沒有可用的 podman → 建議升級 WSL 發行版或改用 Docker |
| RHEL / CentOS 7 主機 | podman 版本過舊，API 不足 → 建議改用 Docker CE |
| subuid 缺少 | `sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 $USER && podman system migrate` |
| WSL 想用 systemd 管理 socket（選配） | `/etc/wsl.conf` 加入 `[boot]` `systemd=true`，再於 Windows 執行 `wsl --shutdown` |
| 只裝了 docker 但沒權限 | `sudo usermod -aG docker $USER` 後重新登入 |

- 預設**只顯示指令、不自動執行**（需要 sudo，由使用者自己決定）
- 選配：`srpm-rebuild doctor --fix` 會列出將要執行的指令，確認後才用 sudo 執行
- CLI 啟動時也會在終端印出同樣的檢查清單（✔ / ✘ + 修正指令）

## 6. 安全隔離

- 每個 job 都在獨立容器內編譯（spec 本質上是任意 shell script），用完即丟
- rootless podman；只掛載該 job 的目錄
- 限制 CPU、記憶體與最長執行時間
- 上傳檔只接受合法的 SRPM（以 header 驗證，不看副檔名）

## 7. 開發順序

1. **核心引擎**（先用 CLI 測通）：環境檢測（第 5 節）→ OS 對照表 → base image 的 lazy 建置與 cache → 重編 → 安裝驗證（在乾淨的目標容器內執行 `dnf install --assumeno ./*.rpm`）
2. **分析步驟**：SRPM 的 BuildRequires 與 `dnf repoquery` 比對、放寬或移除選項
3. **Web 介面**：上傳、選 OS、分析表格、分階段進度條 + SSE log、下載
4. **管理頁**：image 與 job 清單、空間上限、LRU 清理、環境檢查頁
5. **進階**：dnf 快取 volume、靜態綁新版 openssl 模式、`doctor --fix`

## 8. 已知限制

- 放寬版本限制無法解決原始碼真的用到新 API 的情況（例如 OpenSSL 3 的 `EVP_MAC`、provider），這時需要改用較舊的上游版本，或使用第 7 節第 5 步的靜態綁定模式
- RHEL 以相同小版本的 Rocky 代替，極少數 RHEL 專屬套件可能不同
- rpmbuild 階段沒有真實百分比，只能顯示目前階段與時間估算

## 9. 實作指引（給開發 agent）

### 9.1 開發限制

- Go ≥ 1.22，module：`github.com/leoyu0607/srpm-rebuild`
- **盡量零外部相依**（標準函式庫優先）；容器操作直接用 `net/http` 走 unix socket 呼叫 Docker 相容 API，不引入 docker SDK
- 前端：原生 HTML/CSS/JS（不需建置流程），以 `embed` 打包
- 所有使用者介面文字、log 提示、錯誤訊息使用**繁體中文**
- 單一 binary：`srpm-rebuild serve`（Web）、`srpm-rebuild doctor`、`srpm-rebuild build`（CLI，方便測試）

### 9.2 建議專案結構

```
cmd/srpm-rebuild/main.go     子指令分派
internal/rpm/                RPM header 解析（沿用現有 rpmhdr.go）、EVR 比較（rpmvercmp）
internal/osmap/              OS 版本對照表、image 名稱、repo 修正腳本、base 配方 + hash
internal/engine/             Docker 相容 API client（pull 進度、create/start/wait/logs/commit、image 清單/刪除）
internal/doctor/             第 5 節的環境檢測與引導指令
internal/job/                job 狀態機、佇列、image 鎖、階段進度解析（dnf (n/N)、rpmbuild %section）
internal/specedit/           spec 放寬／移除 BuildRequires、Release 後綴
internal/store/              ~/.srpm-rebuild 的 job 紀錄（JSON 檔即可）、LRU 清理
web/                         embed 的前端靜態檔
```

### 9.3 HTTP API（草案）

| 方法 | 路徑 | 說明 |
|---|---|---|
| GET | `/api/doctor` | 環境檢測結果；`POST /api/doctor/recheck` 重新檢查 |
| GET | `/api/os` | 可選的 OS / 版本清單，標示哪些已有 base image |
| POST | `/api/jobs` | multipart 上傳 SRPM + 選項，建立 job 並進入「分析」 |
| GET | `/api/jobs/{id}` | job 狀態、分析結果、階段進度 |
| POST | `/api/jobs/{id}/build` | 帶入放寬／移除的勾選結果，開始重編 |
| GET | `/api/jobs/{id}/events` | SSE：`stage`、`progress`、`log`、`done`、`error` 事件 |
| GET | `/api/jobs/{id}/artifacts` | 打包下載（zip）；`/artifacts/{name}` 下載單檔 |
| GET / DELETE | `/api/images` | base image 清單 / 刪除 |

### 9.4 Job 狀態機

`uploaded → preparing_base (首次才有) → analyzing → awaiting_confirm → installing_deps → building → verifying → done | failed`

每個狀態都要寫進 job 紀錄；服務重啟後，未完成的 job 標成 `failed`（理由：服務中斷）。

### 9.5 各階段驗收條件

1. **核心引擎**
   - `doctor` 在「沒有 podman」「有 podman 但沒有 subuid」「WSL 無 systemd」三種情況都能給出正確的引導
   - `build --os rocky-8.6 x.src.rpm` 第一次會建立 base image，第二次直接沿用（log 可以看出差別）
   - 至少用以下 SRPM 測通：一個無 openssl 相依的小套件、`openssh`（對 el8）
   - 安裝驗證失敗時，報告列出解不開的相依
2. **分析**：對要求 `openssl-devel >= 3.0` 的 SRPM 選 Rocky 8.x，能標示 ⚠️ 並建議放寬；放寬後產出的新 SRPM 中，spec 的版本限制已移除
3. **Web**：分階段進度條與第 4 節一致；重新整理頁面後進度不會遺失
4. **管理**：超過空間上限時會自動刪掉最久沒用的 base image，正在使用中的不會被刪

## 10. 現況

- [x] `rpmhdr.go`：純 Go 的 RPM header 解析（讀 Name/EVR/Arch、Requires/Provides、payload 壓縮方式），無外部相依（隨附，可移到 `internal/rpm/`）
- [ ] 其餘依第 7 節順序進行
