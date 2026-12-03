// Package doctor 執行啟動時的環境檢測，並依偵測到的系統給出安裝／修正指令。
package doctor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 檢查結果狀態。
const (
	OK   = "ok"
	Warn = "warn"
	Fail = "fail"
	Skip = "skip"
)

// Check 是一項檢查。
type Check struct {
	ID     int      `json:"id"`
	Title  string   `json:"title"`
	Status string   `json:"status"`
	Detail string   `json:"detail"`
	Fix    []string `json:"fix,omitempty"`   // 建議執行的指令（介面附複製按鈕）
	Notes  []string `json:"notes,omitempty"` // 補充說明
}

// EnvInfo 是偵測到的主機環境。
type EnvInfo struct {
	OSID      string `json:"os_id"`
	OSLike    string `json:"os_like"`
	OSVersion string `json:"os_version"`
	OSName    string `json:"os_name"`
	WSL       bool   `json:"wsl"`
	Systemd   bool   `json:"systemd"`
	User      string `json:"user"`
	UID       int    `json:"uid"`
}

// Result 是整體檢測結果。
type Result struct {
	Checks    []Check   `json:"checks"`
	Env       EnvInfo   `json:"env"`
	Engine    string    `json:"engine"` // podman / docker / ""
	Socket    string    `json:"socket"`
	Ready     bool      `json:"ready"` // 可以開始編譯
	CheckedAt time.Time `json:"checked_at"`
}

// Fixes 傳回所有失敗項目的修正指令（去重）。
func (r *Result) Fixes() []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range r.Checks {
		if c.Status != Fail {
			continue
		}
		for _, f := range c.Fix {
			if !seen[f] && !strings.HasPrefix(f, "#") {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// System 抽象化對主機的存取，方便測試模擬各種環境。
type System interface {
	GOOS() string
	Getenv(key string) string
	ReadFile(path string) ([]byte, error)
	Exists(path string) bool
	LookPath(name string) (string, error)
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
	UID() int
	Username() string
	// StartPodmanService 在背景啟動 podman system service 並等待 socket 出現。
	StartPodmanService(ctx context.Context, socket string) error
	// PingSocket 連線到 API socket，傳回引擎種類（podman/docker）與版本。
	PingSocket(ctx context.Context, socket string) (kind, version string, err error)
	// RunTestContainer 用指定 image 跑一個立即結束的容器。
	RunTestContainer(ctx context.Context, socket, image string) error
	// HTTPStatus 對 URL 發出請求並回傳狀態碼（沿用 http(s)_proxy）。
	HTTPStatus(ctx context.Context, url string) (int, error)
	// FreeBytes 傳回路徑所在檔案系統的剩餘空間。
	FreeBytes(path string) (int64, error)
	// EngineRoot 傳回容器儲存區路徑（無法得知時為空字串）。
	EngineRoot(ctx context.Context, socket string) string
}

// Options 控制檢測行為。
type Options struct {
	Engine        string // auto / podman / docker
	Socket        string // 手動指定
	TestImage     string
	DataDir       string
	DiskWarnGB    int
	SkipNetwork   bool
	SkipContainer bool
}

// Run 執行全部檢測。
func Run(ctx context.Context, sys System, opt Options) *Result {
	if opt.Engine == "" {
		opt.Engine = "auto"
	}
	r := &Result{CheckedAt: time.Now(), Checks: make([]Check, 0, 8)}
	add := func(c Check) *Check {
		c.ID = len(r.Checks) + 1
		r.Checks = append(r.Checks, c)
		return &r.Checks[len(r.Checks)-1]
	}

	// 1. 所在環境
	env := detectEnv(sys)
	r.Env = env
	c1 := Check{Title: "所在環境", Status: OK}
	if sys.GOOS() != "linux" {
		c1.Status = Fail
		c1.Detail = "srpm-rebuild 只能在 Linux（含 WSL2）上執行，目前是 " + sys.GOOS()
		add(c1)
		r.Ready = false
		return r
	}
	parts := []string{nonEmpty(env.OSName, env.OSID+" "+env.OSVersion)}
	if env.WSL {
		parts = append(parts, "WSL2")
	}
	if env.Systemd {
		parts = append(parts, "systemd 已啟用")
	} else {
		parts = append(parts, "未啟用 systemd")
	}
	c1.Detail = strings.Join(parts, "，")
	if env.WSL && !env.Systemd {
		c1.Notes = append(c1.Notes,
			"WSL 未啟用 systemd：本服務會自行啟動 podman API 子行程，不影響使用。",
			"選配：若想用 systemd 管理 podman socket，可在 /etc/wsl.conf 加入 [boot] systemd=true，再於 Windows 執行 wsl --shutdown。")
		c1.Fix = []string{
			"# 選配：啟用 WSL systemd",
			"printf '[boot]\\nsystemd=true\\n' | sudo tee -a /etc/wsl.conf",
			"# 接著在 Windows 的 PowerShell 執行：wsl --shutdown",
		}
	}
	add(c1)

	wantPodman := opt.Engine == "auto" || opt.Engine == "podman"
	wantDocker := opt.Engine == "auto" || opt.Engine == "docker"
	install := installGuide(env)

	// 2. podman
	podmanOK := false
	c2 := add(Check{Title: "podman 安裝與版本"})
	if !wantPodman {
		c2.Status, c2.Detail = Skip, "設定為只使用 docker"
	} else if _, err := sys.LookPath("podman"); err != nil {
		c2.Status, c2.Detail = Fail, "找不到 podman"
		c2.Fix, c2.Notes = install.podmanFix, install.podmanNotes
	} else {
		ver := podmanVersion(ctx, sys)
		podmanOK = true
		c2.Status, c2.Detail = OK, "podman "+nonEmpty(ver, "（無法取得版本）")
		if ver != "" && majorOf(ver) < 4 {
			c2.Status = Warn
			c2.Detail += "，建議使用 4.0 以上（舊版 API 功能不足）"
			c2.Notes = install.podmanNotes
		}
	}

	// 3. rootless 前置條件
	c3 := add(Check{Title: "rootless 前置條件（subuid / subgid / newuidmap）"})
	switch {
	case !podmanOK:
		c3.Status, c3.Detail = Skip, "未使用 podman"
	case env.UID == 0:
		c3.Status, c3.Detail = OK, "以 root 執行，不需要 rootless 設定"
	default:
		var miss []string
		if !hasSubID(sys, "/etc/subuid", env) {
			miss = append(miss, "/etc/subuid")
		}
		if !hasSubID(sys, "/etc/subgid", env) {
			miss = append(miss, "/etc/subgid")
		}
		_, nerr := sys.LookPath("newuidmap")
		if len(miss) == 0 && nerr == nil {
			c3.Status, c3.Detail = OK, "使用者 "+env.User+" 已設定 subuid/subgid"
		} else {
			c3.Status = Fail
			var d []string
			if len(miss) > 0 {
				d = append(d, strings.Join(miss, "、")+" 沒有使用者 "+env.User)
				c3.Fix = append(c3.Fix, "sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 $USER && podman system migrate")
			}
			if nerr != nil {
				d = append(d, "找不到 newuidmap")
				c3.Fix = append(c3.Fix, install.uidmapFix)
			}
			c3.Detail = strings.Join(d, "；")
		}
	}

	// 4. API socket
	c4 := add(Check{Title: "podman API socket"})
	if podmanOK {
		sock := opt.Socket
		if sock == "" {
			sock = PodmanSocketPath(sys)
		}
		started := false
		needStart := !sys.Exists(sock)
		if !needStart && opt.Socket == "" {
			// socket 檔存在但連不上（例如上次的子行程被強制結束留下的舊檔）→ 重新啟動
			if _, _, err := sys.PingSocket(ctx, sock); err != nil {
				needStart = true
			}
		}
		if needStart {
			if err := sys.StartPodmanService(ctx, sock); err != nil {
				c4.Status, c4.Detail = Fail, "無法啟動 podman system service："+err.Error()
			} else {
				started = true
			}
		}
		if c4.Status == "" {
			if kind, ver, err := sys.PingSocket(ctx, sock); err != nil {
				c4.Status, c4.Detail = Fail, sock+" 無法連線："+err.Error()
				c4.Fix = []string{"podman system service --time=0 unix://" + sock + " &"}
			} else {
				c4.Status = OK
				c4.Detail = fmt.Sprintf("%s（%s %s）", sock, kind, ver)
				if started {
					c4.Detail += "；socket 原本不存在，已由本服務啟動 podman system service 子行程"
					if !env.Systemd {
						c4.Notes = append(c4.Notes, "沒有 systemd 時不需額外設定，服務會自行管理 podman API。")
					}
				}
				r.Engine, r.Socket = "podman", sock
			}
		}
	} else {
		c4.Status, c4.Detail = Skip, "未使用 podman"
	}

	// 5. 備援：docker
	c5 := add(Check{Title: "備援：docker"})
	switch {
	case r.Engine != "":
		c5.Status, c5.Detail = Skip, "已使用 podman"
	case !wantDocker:
		c5.Status, c5.Detail = Skip, "設定為只使用 podman"
	default:
		sock := "/var/run/docker.sock"
		if opt.Socket != "" && opt.Engine == "docker" {
			sock = opt.Socket
		} else if h := sys.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") {
			sock = strings.TrimPrefix(h, "unix://")
		}
		if !sys.Exists(sock) {
			c5.Status, c5.Detail = Fail, "找不到 "+sock
			c5.Fix, c5.Notes = install.dockerFix, install.dockerNotes
		} else if kind, ver, err := sys.PingSocket(ctx, sock); err != nil {
			c5.Status = Fail
			if strings.Contains(strings.ToLower(err.Error()), "permission denied") {
				c5.Detail = "目前使用者沒有權限存取 " + sock
				c5.Fix = []string{"sudo usermod -aG docker $USER"}
				c5.Notes = []string{"加入 docker 群組後需重新登入（WSL 可執行 wsl --shutdown 後重開）。"}
			} else {
				c5.Detail = sock + " 無法連線：" + err.Error()
				c5.Fix = []string{"sudo systemctl enable --now docker"}
			}
		} else {
			c5.Status, c5.Detail = OK, fmt.Sprintf("%s（%s %s）", sock, kind, ver)
			r.Engine, r.Socket = "docker", sock
			// 有 docker 可用時，podman 相關失敗降為警告
			for i := range r.Checks[1:4] {
				if r.Checks[1+i].Status == Fail {
					r.Checks[1+i].Status = Warn
					r.Checks[1+i].Detail += "（已改用 docker）"
				}
			}
		}
	}

	// 6. 實際能跑容器
	c6 := add(Check{Title: "實際執行測試容器"})
	switch {
	case r.Engine == "":
		c6.Status, c6.Detail = Fail, "沒有可用的容器引擎，請先依上方指示安裝 podman 或 docker"
	case opt.SkipContainer:
		c6.Status, c6.Detail = Skip, "已略過"
	default:
		img := nonEmpty(opt.TestImage, "docker.io/library/busybox:latest")
		if err := sys.RunTestContainer(ctx, r.Socket, img); err != nil {
			c6.Status, c6.Detail = Fail, "執行 "+img+" 失敗："+err.Error()
			if strings.Contains(err.Error(), "newuidmap") || strings.Contains(err.Error(), "subuid") {
				c6.Fix = []string{"sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 $USER && podman system migrate"}
			}
		} else {
			c6.Status, c6.Detail = OK, "可以正常建立與執行容器（"+img+"）"
		}
	}

	// 7. 網路
	c7 := add(Check{Title: "網路連線（registry 與 repo）"})
	if opt.SkipNetwork {
		c7.Status, c7.Detail = Skip, "已略過"
	} else {
		var bad, good []string
		for _, u := range []string{
			"https://registry-1.docker.io/v2/",
			"https://quay.io/v2/",
			"https://dl.rockylinux.org/",
			"https://vault.centos.org/",
			"https://vault.almalinux.org/",
		} {
			host := strings.Split(strings.TrimPrefix(u, "https://"), "/")[0]
			if code, err := sys.HTTPStatus(ctx, u); err != nil || code >= 500 {
				bad = append(bad, host)
			} else {
				good = append(good, host)
			}
		}
		proxy := nonEmpty(sys.Getenv("https_proxy"), sys.Getenv("HTTPS_PROXY"), sys.Getenv("http_proxy"), sys.Getenv("HTTP_PROXY"))
		if len(bad) == 0 {
			c7.Status, c7.Detail = OK, "可連線："+strings.Join(good, "、")
		} else {
			c7.Status, c7.Detail = Warn, "無法連線："+strings.Join(bad, "、")
			c7.Notes = []string{"若公司需透過 proxy 上網，請在啟動前設定 https_proxy / http_proxy 環境變數。"}
		}
		if proxy != "" {
			c7.Detail += "；使用 proxy：" + proxy + "（也會帶入編譯容器）"
		}
	}

	// 8. 磁碟空間
	c8 := add(Check{Title: "磁碟空間"})
	warnGB := opt.DiskWarnGB
	if warnGB <= 0 {
		warnGB = 10
	}
	var dd []string
	low := false
	paths := []struct{ label, path string }{{"資料目錄", opt.DataDir}}
	if r.Engine != "" {
		if root := sys.EngineRoot(ctx, r.Socket); root != "" {
			paths = append(paths, struct{ label, path string }{"容器儲存區", root})
		}
	}
	for _, p := range paths {
		if p.path == "" {
			continue
		}
		free, err := sys.FreeBytes(existingParent(sys, p.path))
		if err != nil {
			dd = append(dd, p.label+" "+p.path+"：無法取得")
			continue
		}
		gb := float64(free) / (1 << 30)
		dd = append(dd, fmt.Sprintf("%s %s：剩餘 %.1f GB", p.label, p.path, gb))
		if gb < float64(warnGB) {
			low = true
		}
	}
	c8.Status, c8.Detail = OK, strings.Join(dd, "；")
	if low {
		c8.Status = Warn
		c8.Notes = []string{fmt.Sprintf("剩餘空間低於 %d GB，base image 與編譯可能失敗；可到「映像管理」刪除不用的 image。", warnGB)}
	}

	r.Ready = r.Engine != "" && (c6.Status == OK || c6.Status == Skip)
	return r
}

func existingParent(sys System, p string) string {
	for p != "/" && p != "." && p != "" && !sys.Exists(p) {
		p = filepath.Dir(p)
	}
	return p
}

func nonEmpty(s ...string) string {
	for _, x := range s {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

func majorOf(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(strings.TrimPrefix(v, "v"), ".", 2)[0])
	return n
}

func detectEnv(sys System) EnvInfo {
	e := EnvInfo{UID: sys.UID(), User: sys.Username()}
	if b, err := sys.ReadFile("/etc/os-release"); err == nil {
		kv := parseOSRelease(b)
		e.OSID, e.OSLike, e.OSVersion, e.OSName = kv["ID"], kv["ID_LIKE"], kv["VERSION_ID"], kv["PRETTY_NAME"]
	}
	if sys.Getenv("WSL_DISTRO_NAME") != "" {
		e.WSL = true
	} else if b, err := sys.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
		e.WSL = true
	}
	e.Systemd = sys.Exists("/run/systemd/system")
	return e
}

func parseOSRelease(b []byte) map[string]string {
	m := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok {
			m[k] = strings.Trim(v, `"'`)
		}
	}
	return m
}

func podmanVersion(ctx context.Context, sys System) string {
	out, err := sys.Output(ctx, "podman", "version", "--format", "json")
	if err != nil {
		out, err = sys.Output(ctx, "podman", "--version")
		if err != nil {
			return ""
		}
		f := strings.Fields(string(out))
		return f[len(f)-1]
	}
	var v struct {
		Client struct{ Version string }
	}
	if json.Unmarshal(out, &v) == nil {
		return v.Client.Version
	}
	return ""
}

func hasSubID(sys System, path string, env EnvInfo) bool {
	b, err := sys.ReadFile(path)
	if err != nil {
		return false
	}
	uid := strconv.Itoa(env.UID)
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.SplitN(strings.TrimSpace(sc.Text()), ":", 2)
		if len(f) == 2 && (f[0] == env.User || f[0] == uid) {
			return true
		}
	}
	return false
}

// PodmanSocketPath 傳回 podman API socket 的預設位置。
func PodmanSocketPath(sys System) string {
	if sys.UID() == 0 {
		return "/run/podman/podman.sock"
	}
	if d := sys.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return strings.TrimRight(d, "/") + "/podman/podman.sock"
	}
	if d := fmt.Sprintf("/run/user/%d", sys.UID()); sys.Exists(d) {
		return d + "/podman/podman.sock"
	}
	return fmt.Sprintf("/tmp/podman-run-%d/podman/podman.sock", sys.UID())
}

type guide struct {
	podmanFix   []string
	podmanNotes []string
	dockerFix   []string
	dockerNotes []string
	uidmapFix   string
}

func installGuide(env EnvInfo) guide {
	major := majorOf(env.OSVersion)
	like := " " + env.OSID + " " + env.OSLike + " "
	dockerCE := []string{
		"sudo yum install -y yum-utils",
		"sudo yum-config-manager --add-repo https://download.docker.com/linux/centos/docker-ce.repo",
		"sudo yum install -y docker-ce docker-ce-cli containerd.io",
		"sudo systemctl enable --now docker",
		"sudo usermod -aG docker $USER",
	}
	g := guide{uidmapFix: "sudo dnf install -y shadow-utils"}
	switch {
	case strings.Contains(like, " rhel ") || strings.Contains(like, " centos ") || strings.Contains(like, " fedora ") ||
		env.OSID == "rocky" || env.OSID == "almalinux":
		if major > 0 && major <= 7 {
			g.podmanFix = []string{"# CentOS / RHEL 7 的 podman 版本過舊，API 不足，建議改用 Docker CE："}
			g.podmanFix = append(g.podmanFix, dockerCE...)
			g.podmanNotes = []string{"RHEL / CentOS 7 主機的 podman 版本過舊，建議改用 Docker CE。"}
			g.dockerFix = dockerCE
			g.uidmapFix = "sudo yum install -y shadow-utils"
		} else {
			g.podmanFix = []string{"sudo dnf install -y podman"}
			g.dockerFix = []string{"# 建議改用 podman：sudo dnf install -y podman"}
		}
	case env.OSID == "ubuntu" && major > 0 && major < 22:
		g.podmanFix = []string{"# Ubuntu 20.04 官方 repo 沒有可用的 podman，建議升級 WSL 發行版（22.04+）或改用 Docker"}
		g.podmanNotes = []string{"Ubuntu 20.04 官方 repo 沒有可用的 podman → 建議升級到 22.04 以上，或改用 Docker。"}
		g.dockerFix = []string{"sudo apt update && sudo apt install -y docker.io", "sudo usermod -aG docker $USER"}
		g.uidmapFix = "sudo apt install -y uidmap"
	case env.OSID == "ubuntu" || env.OSID == "debian" || strings.Contains(like, " debian ") || strings.Contains(like, " ubuntu "):
		g.podmanFix = []string{"sudo apt update && sudo apt install -y podman uidmap slirp4netns"}
		g.dockerFix = []string{"# 建議改用 podman：sudo apt update && sudo apt install -y podman uidmap slirp4netns"}
		g.uidmapFix = "sudo apt install -y uidmap"
	default:
		g.podmanFix = []string{"# 請用發行版的套件管理器安裝 podman（建議 4.0 以上）"}
		g.dockerFix = []string{"# 請安裝 podman 或 Docker"}
	}
	if env.WSL {
		g.dockerNotes = append(g.dockerNotes, "WSL 也可使用 Docker Desktop 的 WSL 整合（Settings → Resources → WSL integration）。")
	}
	return g
}

// osSystem 用真實作業系統實作 System 的共用部分。
type osSystem struct{}

func (osSystem) Getenv(k string) string            { return os.Getenv(k) }
func (osSystem) ReadFile(p string) ([]byte, error) { return os.ReadFile(p) }
func (osSystem) Exists(p string) bool              { _, err := os.Stat(p); return err == nil }
