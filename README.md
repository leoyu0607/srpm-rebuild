# srpm-rebuild

上傳 SRPM、選擇客戶的 OS 版本，自動在**相同小版本的乾淨容器**內重編，產出可直接裝在客戶舊環境的 RPM。
適合處理「官方 RPM 要求較新的 openssl 等套件，客戶的舊系統裝不起來」這類問題。

- 單一 Go binary，前端以 `embed` 打包，零外部 Go 相依
- 容器引擎：podman（優先，rootless）→ docker（備援），直接走 Docker 相容 API 的 unix socket
- 客戶機上**不需要執行任何程式**；選定的 OS 小版本就是目標環境
- 所有介面、log 提示與錯誤訊息皆為繁體中文

## 支援的目標 OS

| 選項 | 使用的 image | repo |
|---|---|---|
| CentOS 7.9 | `centos:7` | vault.centos.org |
| Rocky 8.4–8.10 / 9.0–9.8 | `rockylinux/rockylinux:<minor>` | 已進 vault 的小版本用 `dl.rockylinux.org/vault`，最新小版本用正式 repo |
| Alma 8.4–8.10 / 9.0–9.8 | `almalinux:<minor>` | 同上（`vault.almalinux.org`） |
| RHEL 8.x / 9.x | 相同小版本的 Rocky | 介面標示「RHEL 8.6（以 Rocky 8.6 編譯）」 |

是否已進 vault 會在執行時自動判斷（對 vault 送 HEAD 請求），之後該小版本移入 vault 時配方 hash 會改變並自動重建。
其他版本可在 `config.yaml` 的 `extra_versions` 加入（例如 `rocky-9.9,alma-10.0`）。架構支援 `x86_64` 與 `aarch64`（非原生架構需要主機安裝 qemu-user-static）。

## 安裝

需要 Linux（公司 Linux server 或 Windows 的 WSL2）且可連外網。從 [Releases](https://github.com/leoyu0607/srpm-rebuild/releases) 下載對應架構的 binary（目前最新版為 v0.2.0）：

```bash
# x86_64（aarch64 主機把 amd64 換成 arm64）
curl -L -o srpm-rebuild https://github.com/leoyu0607/srpm-rebuild/releases/download/v0.2.0/srpm-rebuild-linux-amd64
chmod +x srpm-rebuild
sudo mv srpm-rebuild /usr/local/bin/     # 或放在 PATH 中的任何位置

srpm-rebuild version                      # srpm-rebuild v0.2.0
srpm-rebuild doctor                       # 檢查容器引擎，缺什麼會給出對應的安裝指令
```

或自行編譯（Go 1.22 以上）：

```bash
go build -o srpm-rebuild ./cmd/srpm-rebuild
```

從 v0.1.0 升級只需替換 binary；資料目錄與設定檔沿用。v0.1.0 建立的 `config.yaml` 若 `epel8_url` 仍是 `.../pub/archive/epel/8.10/...`，請改為 `https://dl.fedoraproject.org/pub/epel/8/Everything/{arch}/`（或刪除設定檔讓它重新產生）。

## 快速開始

```bash
srpm-rebuild serve                 # 開啟 http://127.0.0.1:8080
```

1. 「新工作」上傳 SRPM，選目標版本（例如 Rocky Linux 8.10），按「上傳並分析」
2. 第一次使用某個版本會先建立編譯環境（約數分鐘，之後沿用）
3. 看相依分析結果，有問題的項目選擇處理方式，按「開始重編」
4. 完成後下載 RPM（或「全部下載（zip）」），把 RPM 帶到客戶機安裝

## 使用方式

### Web 介面

```bash
srpm-rebuild serve            # 預設 http://127.0.0.1:8080
```

1. **上傳與選擇**：SRPM、發行版 → 版本 → 架構；進階選項有 EPEL、nocheck、Release 後綴、`--define`、`--with/--without`、額外 BuildRequires、額外相依 RPM
2. **分析**（還不會開始編）：在目標環境中以 `rpmspec -q --buildrequires` 取得 BuildRequires，逐項用 `dnf repoquery` 比對
   - ✅ 可滿足／⚠️ 版本不足（例：要求 `openssl-devel >= 3.0`，目標只有 1.1.1k）／❌ repo 找不到
   - 有問題的項目可選「放寬版本限制」或「移除」
   - `/bin/login` 這類舊路徑在 el8 以後已併入 `/usr`，會標示 ⚠️ 並建議「改用 /usr 路徑」
   - spec 沒宣告、但編譯需要的套件（例如舊 spec 只寫 `pam` 而不是 `pam-devel`），可填在「額外 BuildRequires」，重新編譯時也能修改，不需重新上傳
3. **編譯與結果**：分階段進度條與即時 log（SSE；關掉頁面再回來會接續顯示）→ 在**不含編譯工具的乾淨目標容器**中以 `dnf install --assumeno` 試裝 → 下載 RPM、新 SRPM、build.log、驗證報告（可打包成 zip）
4. **失敗後調整再編**：編譯失敗或驗證失敗時，job 頁面的分析表仍可修改（處理方式、額外 BuildRequires），按「重新編譯」即可，不需重新上傳；失敗訊息會盡量指出原因（例如缺少的標頭檔、原始碼需要 OpenSSL 3 API）

| 分析狀態 | 意思 | 可選的處理方式（預設） |
|---|---|---|
| ✅ 可滿足 | 目標 repo 有符合的套件 | — |
| ⚠️ 版本不足 | 有這個套件但版本太舊 | **放寬版本限制**／移除／不處理 |
| ⚠️ 舊路徑 | `/bin`、`/sbin`、`/lib` 路徑在目標上已併入 `/usr` | **改用 /usr 路徑**／移除／不處理 |
| ❌ repo 找不到 | 目標 repo 沒有 | 不處理（建議啟用 EPEL、上傳額外相依 RPM）／移除 |
| ◇ 條件式相依 | `(a or b)` 之類的 rich dependency | 不自動判斷 |
| 額外加入 | 由「額外 BuildRequires」加入，不在 spec 中 | — |

### CLI

```bash
srpm-rebuild os                                          # 列出可選版本
srpm-rebuild build --os rocky-8.6 openssh-9.9p1-1.el9.src.rpm
srpm-rebuild build --os rhel-8.6 --auto-relax --out ./out openssh-9.9p1-1.el9.src.rpm
srpm-rebuild build --os centos-7.9 --epel --nocheck --release-suffix .ai3 \
    --define 'dist .el7_9' --with gssapi --extra ./libfoo-1.2-1.el7.x86_64.rpm x.src.rpm
srpm-rebuild build --os rocky-8.10 --auto-relax --add-br pam-devel,gtk2-devel x.src.rpm
```

建議流程：先 `--analyze-only` 看相依，再決定要加哪些旗標。分析有未處理的問題時，`build` 會停下並以結束碼 `2` 提示可用的旗標。

| 旗標 | 說明 |
|---|---|
| `--auto-relax` | 套用所有建議：放寬「版本不足」的 BuildRequires、`/bin`、`/sbin` 等舊路徑改用 `/usr` 路徑 |
| `--add-br pam-devel` | 額外 BuildRequires：spec 沒宣告、但編譯需要的套件，從目標 repo 安裝（可重複或逗號分隔） |
| `--relax a,b` / `--remove c` | 個別指定放寬或移除 |
| `--force` | 分析有問題時仍照原 spec 編譯 |
| `--analyze-only` | 只做分析 |
| `--out DIR` | 把產出檔複製到 DIR |
| `-q` | 不顯示 log，只顯示階段與進度 |

結束碼：`0` 成功、`1` 失敗、`2` 有相依未處理（需加旗標決定）、`3` 編譯成功但安裝驗證失敗。

同一個資料目錄同時只能有一個 srpm-rebuild 行程（`serve` 或 `build`）。`serve` 執行中時，CLI 的 `build` 會直接提示改用 Web 介面；若要同時用 CLI，請以 `SRPM_REBUILD_HOME=/其他目錄` 指定另一個資料目錄（base image 是放在容器引擎裡，兩邊會共用）。

### 範例：把上游 openssh 重編成 el8

Rocky 9 的 openssh SRPM 帶有使用 OpenSSL 3 API 的 patch，在 el8 上無法編譯（見[已知限制](#已知限制)）。改用 OpenSSH 官方 tarball 附的 spec 即可：

```bash
# 1. 從上游 tarball 做出 SRPM（tarball 內附 contrib/redhat/openssh.spec）
curl -LO https://cdn.openbsd.org/pub/OpenBSD/OpenSSH/portable/openssh-9.9p1.tar.gz
mkdir -p rb/SPECS rb/SOURCES && cp openssh-9.9p1.tar.gz rb/SOURCES/
tar -xzOf openssh-9.9p1.tar.gz openssh-9.9p1/contrib/redhat/openssh.spec > rb/SPECS/openssh.spec
# spec 宣告了 x11-ssh-askpass 原始碼（上游沒附），先放進 SOURCES 才能做 SRPM
curl -L -o rb/SOURCES/x11-ssh-askpass-1.2.4.1.tar.gz \
    https://deb.debian.org/debian/pool/main/s/ssh-askpass/ssh-askpass_1.2.4.1.orig.tar.gz
rpmbuild -bs --define "_topdir $PWD/rb" --define 'dist %{nil}' rb/SPECS/openssh.spec

# 2. 先分析
srpm-rebuild build --os rocky-8.10 --define 'skip_x11_askpass 1' --define 'skip_gnome_askpass 1' \
    --analyze-only rb/SRPMS/openssh-9.9p1-1.src.rpm
#   ⚠️ /bin/login  目標：util-linux-2.32.1-50.el8_10（目標已併入 /usr，建議改用 /usr 路徑）

# 3. 重編：套用建議，並補上 spec 漏寫的 pam-devel（舊 spec 只寫了 pam）
srpm-rebuild build --os rocky-8.10 --define 'skip_x11_askpass 1' --define 'skip_gnome_askpass 1' \
    --auto-relax --add-br pam-devel --out ./out rb/SRPMS/openssh-9.9p1-1.src.rpm
#   spec： 改用 /usr 路徑：/bin/login → /usr/bin/login
#   ✔ 安裝驗證通過
```

- `skip_x11_askpass`／`skip_gnome_askpass` 是 spec 本身的開關，跳過需要額外原始碼與 GTK 的 askpass 子套件
- 產出的 `openssh`、`openssh-clients`、`openssh-server` 連結 el8 內建的 OpenSSL 1.1（`libcrypto.so.1.1`）
- 在 Web 介面操作相同：進階選項填 `--define`，分析表中 `/bin/login` 預設就是「改用 /usr 路徑」，「額外 BuildRequires」填 `pam-devel`
- 若一開始沒填 `pam-devel`，編譯會在 `%build` 失敗並提示找不到 PAM 標頭檔；在 job 頁面補上後按「重新編譯」即可

### 環境檢測

服務啟動時會自動檢測，也可單獨執行：

```bash
srpm-rebuild doctor           # 顯示 ✔ / ⚠ / ✘ 與修正指令
srpm-rebuild doctor --fix     # 列出將執行的指令，確認後才用 sudo 執行
```

檢查項目：所在環境（含 WSL、systemd）、podman 版本（建議 ≥ 4.0）、rootless 前置條件（subuid/subgid/newuidmap）、API socket（不存在時自行啟動 `podman system service --time=0` 子行程，WSL 沒有 systemd 也能用）、docker 備援與權限、實際跑一個測試容器、registry 與 repo 連線（沿用 `http(s)_proxy`，也會帶入編譯容器）、磁碟空間。

檢測沒過時服務仍會啟動，但編譯功能暫時停用；修好後在「環境檢查」頁按「重新檢查」即可，不用重啟服務。

## 運作方式

```
官方 image ──(設定 vault repo、distro-sync、makecache)──▶ srpm-rebuild/target:<os>-<arch>-<hash>   ← 安裝驗證用（乾淨）
                                                                │
                                         (安裝 rpm-build、gcc…) ▼
                                                       srpm-rebuild/base:<os>-<arch>-<hash>     ← 分析與編譯用
```

- **用到才建、建過保存**：第一次選某版本時才建立；`<hash>` 是配方內容的 hash，配方改變就自動重建
- 已進 vault 的小版本內容不會再變，cache 永遠有效；「最新版」小版本會在 `latest_rebuild_days` 天後自動重建，也可在「映像管理」頁手動重建
- 同一個環境有多個 job 同時需要時只建一次（對每個 image 加鎖）
- **空間管理**：「映像管理」頁列出環境（版本、大小、最後使用時間）可手動刪除；超過 `image_space_limit_gb` 時依 LRU 自動清理，使用中的不會被刪
- 每個 job 都在獨立容器內編譯，用完即丟；只掛載該 job 的目錄；限制 CPU、記憶體與最長執行時間（rootless 環境不支援 cgroup 限制時會自動改為不限制並提示）
- 上傳檔以 RPM 檔頭驗證（不看副檔名），二進位 RPM 不能當 SRPM 上傳

Job 狀態：`uploaded → preparing_base（首次才有）→ analyzing → awaiting_confirm → installing_deps → building → verifying → done | failed`。服務重啟後，未完成的 job 會標成 `failed`（服務中斷）。

## 設定

第一次執行會產生 `~/.srpm-rebuild/config.yaml`（含說明）：

| 鍵 | 預設 | 說明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | Web 綁定位址（沒有登入機制，請勿對外開放） |
| `engine` / `socket` | `auto` / 自動 | 容器引擎與 API socket |
| `max_parallel` | 2 | 同時執行的 job 數 |
| `cpus` / `memory_mb` | CPU 數 / 8192 | 每個編譯容器的資源上限（0 = 不限制） |
| `build_timeout_min` | 240 | 單一 job 最長執行時間 |
| `image_space_limit_gb` | 30 | base image 空間上限（0 = 不限制） |
| `latest_rebuild_days` | 7 | 最新小版本的環境幾天後自動重建 |
| `job_keep_count` / `job_keep_days` | 100 / 30 | job 目錄保留筆數與天數 |
| `dnf_cache` | false | 使用 dnf 快取 volume（一併納入空間上限） |
| `epel7_url` / `epel8_url` / `epel9_url` | dl.fedoraproject.org | EPEL 位址（EPEL 7 已移到 archive） |
| `extra_versions` | 空 | 額外的 OS 版本 |

## HTTP API

| 方法 | 路徑 | 說明 |
|---|---|---|
| GET | `/api/doctor` | 環境檢測結果；`POST /api/doctor/recheck` 重新檢查 |
| GET | `/api/os` | 可選的 OS／版本，標示哪些已有 base image |
| POST | `/api/jobs` | multipart 上傳 SRPM + 選項，建立 job 並進入分析（欄位見下方） |
| GET | `/api/jobs` / `/api/jobs/{id}` | job 清單 / 狀態、分析結果、階段進度 |
| POST | `/api/jobs/{id}/build` | 開始（或重新）編譯，body 見下方 |
| POST | `/api/jobs/{id}/cancel` | 取消；`DELETE /api/jobs/{id}` 刪除 |
| GET | `/api/jobs/{id}/events` | SSE：`stage`、`progress`、`log`、`done`、`error` |
| GET | `/api/jobs/{id}/artifacts` | 打包下載（zip）；`/artifacts/{name}` 下載單檔；`/log` 完整 log |
| GET / DELETE | `/api/images` / `/api/images/{tag}` | base 環境清單 / 刪除；`POST /api/images/prepare` 預先建立或重建 |

會改變狀態的請求需帶 `X-Requested-With: srpm-rebuild` 標頭（防止其他網站對本機服務發出請求）。

`POST /api/jobs` 的 multipart 欄位：`srpm`（檔案）、`extra`（額外相依 RPM，可多個）、`os`（例如 `rocky-8.10`）、`arch`、`epel`、`nocheck`（有值即啟用）、`release_suffix`、`defines`（每行一個）、`with`、`without`、`extra_buildrequires`（逗號或空白分隔）。

`POST /api/jobs/{id}/build` 的 body：

```json
{
  "decisions": {
    "openssl-devel": "relax",
    "/bin/login": "usrmove",
    "nosuch-devel": "remove"
  },
  "extra_buildrequires": ["pam-devel"]
}
```

`decisions` 的值為 `relax`（放寬版本限制）、`usrmove`（改用 /usr 路徑）、`remove`（移除）。`extra_buildrequires` 省略時沿用 job 原本的設定，給陣列（包含空陣列）時取代原本的設定。

```bash
# 例：以 curl 建立 job
curl -H 'X-Requested-With: srpm-rebuild' -F srpm=@x.src.rpm -F os=rocky-8.10 -F arch=x86_64 \
     -F extra_buildrequires=pam-devel http://127.0.0.1:8080/api/jobs
```

## 已知限制

- 放寬版本限制無法解決原始碼真的用到新 API 的情況（例如 OpenSSL 3 的 `EVP_MAC`、provider），這時需要改用較舊的上游版本。
  spec 不一定會宣告這類需求：例如 Rocky 9 的 `openssh-9.9p1` SRPM 只要求 `openssl-devel >= 0.9.8j`，分析全數通過，但它的 patch 用到 `openssl/core_names.h`，在 el8 上 `%build` 會失敗；遇到這類錯誤時，失敗訊息會直接指出缺少的標頭檔或 OpenSSL 3 API
- RHEL 以相同小版本的 Rocky 代替，極少數 RHEL 專屬套件可能不同
- rpmbuild 階段沒有真實百分比，只能顯示目前階段（`%prep → %build → %install → %check → 打包`）與上次編譯時間的估算
- spec 的放寬／移除以文字比對 BuildRequires；由巨集產生的相依可能找不到，會在結果中標示
- 尚未實作：靜態綁定新版 openssl 的編譯模式（PLAN 第 7 節第 5 步）

## 開發

```bash
go test ./...
GOOS=linux go build ./cmd/srpm-rebuild
```

| 目錄 | 內容 |
|---|---|
| `cmd/srpm-rebuild` | 子指令分派（serve / doctor / build / os） |
| `internal/rpm` | 純 Go 的 RPM 檔頭解析、rpmvercmp 與 EVR 比較 |
| `internal/osmap` | OS 版本對照表、image、repo 設定、base 配方與 hash、vault 判斷 |
| `internal/engine` | Docker 相容 API client（pull 進度、create/start/logs/wait/commit、image 清單／刪除） |
| `internal/doctor` | 環境檢測與安裝引導 |
| `internal/job` | job 狀態機、佇列、base image 管理與 LRU、進度解析、容器內腳本 |
| `internal/specedit` | spec 放寬／移除 BuildRequires、改用 /usr 路徑、Release 後綴 |
| `internal/store` | `~/.srpm-rebuild` 的 JSON 紀錄、job 清理、LRU 選擇 |
| `internal/server` | HTTP API 與 SSE |
| `web` | 前端（原生 HTML/CSS/JS，embed 打包） |

設計規劃見 [PLAN.md](PLAN.md)。

## 版本紀錄

### v0.2.0（2026-12-03）

- 新增「額外 BuildRequires」：spec 沒宣告、但編譯需要的套件可直接從目標 repo 安裝（CLI `--add-br`；Web 新工作的進階選項與 job 頁面的分析表），重新編譯時可修改，不需重新上傳
- 新增 `/bin`、`/sbin`、`/lib` 舊路徑偵測：目標上已併入 `/usr` 時標示 ⚠️ 並建議「改用 /usr 路徑」，自動改寫 spec；`--auto-relax` 會一併套用
- `--auto-relax` 改為套用所有建議（放寬版本不足、改用 /usr 路徑）
- 修正：上傳區虛線框破圖、log 展開列重複的三角形、相依說明文字字型、映像管理頁「最新版」重複顯示
- 實測：上游 openssh 9.9p1 SRPM 重編為 el8（Rocky 8.10）並通過安裝驗證

### v0.1.0（2026-12-03）

- 第一版：環境檢測與安裝引導、OS 對照表（CentOS 7.9／Rocky／Alma／RHEL）與 vault 自動判斷、base image 用到才建與 LRU 清理、BuildRequires 分析與放寬／移除、重編、乾淨目標容器內的安裝驗證、Web 介面（分階段進度、SSE 即時 log）與 CLI

## 授權

MIT
