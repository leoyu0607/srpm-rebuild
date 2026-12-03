// Package config 讀寫 ~/.srpm-rebuild/config.yaml。
// 為了零外部相依，只支援「key: value」的單層 YAML（# 註解、引號字串）。
package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
)

// Config 是服務設定。yaml 標籤即設定檔中的鍵名。
type Config struct {
	Listen            string `yaml:"listen"`
	Engine            string `yaml:"engine"`               // auto / podman / docker
	Socket            string `yaml:"socket"`               // 手動指定 API socket 路徑
	MaxParallel       int    `yaml:"max_parallel"`         // 同時執行的 job 數
	CPUs              int    `yaml:"cpus"`                 // 每個編譯容器的 CPU 上限（0 = 不限制）
	MemoryMB          int    `yaml:"memory_mb"`            // 每個編譯容器的記憶體上限（0 = 不限制）
	BuildTimeoutMin   int    `yaml:"build_timeout_min"`    // 單一 job 最長執行時間
	MaxUploadMB       int    `yaml:"max_upload_mb"`        // 上傳大小上限
	ImageSpaceLimitGB int    `yaml:"image_space_limit_gb"` // base image 空間上限（0 = 不限制）
	LatestRebuildDays int    `yaml:"latest_rebuild_days"`  // 非 vault（最新小版本）的 base 幾天後自動重建（0 = 不自動）
	JobKeepCount      int    `yaml:"job_keep_count"`       // 保留最近幾筆 job（0 = 不限制）
	JobKeepDays       int    `yaml:"job_keep_days"`        // 保留幾天內的 job（0 = 不限制）
	DnfCache          bool   `yaml:"dnf_cache"`            // 是否使用 dnf 快取 volume
	TestImage         string `yaml:"test_image"`           // 環境檢測用的小 image
	DiskWarnGB        int    `yaml:"disk_warn_gb"`         // 剩餘空間低於多少 GB 時警告
	EPEL7URL          string `yaml:"epel7_url"`
	EPEL8URL          string `yaml:"epel8_url"`
	EPEL9URL          string `yaml:"epel9_url"`
	ExtraVersions     string `yaml:"extra_versions"` // 額外的 OS 版本，逗號分隔，例如 "rocky-9.9,alma-9.9"
}

// Default 傳回預設設定。
func Default() Config {
	return Config{
		Listen:            "127.0.0.1:8080",
		Engine:            "auto",
		MaxParallel:       2,
		CPUs:              runtime.NumCPU(),
		MemoryMB:          8192,
		BuildTimeoutMin:   240,
		MaxUploadMB:       2048,
		ImageSpaceLimitGB: 30,
		LatestRebuildDays: 7,
		JobKeepCount:      100,
		JobKeepDays:       30,
		TestImage:         "docker.io/library/busybox:latest",
		DiskWarnGB:        10,
		EPEL7URL:          "https://dl.fedoraproject.org/pub/archive/epel/7/{arch}/",
		EPEL8URL:          "https://dl.fedoraproject.org/pub/archive/epel/8.10/Everything/{arch}/",
		EPEL9URL:          "https://dl.fedoraproject.org/pub/epel/9/Everything/{arch}/",
	}
}

// DataDir 傳回資料目錄（$SRPM_REBUILD_HOME 或 ~/.srpm-rebuild）。
func DataDir() string {
	if d := os.Getenv("SRPM_REBUILD_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".srpm-rebuild")
}

// Load 讀取設定；檔案不存在時寫出含註解的預設檔。
func Load(dir string) (Config, error) {
	c := Default()
	path := filepath.Join(dir, "config.yaml")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			_ = os.WriteFile(path, []byte(Template(c)), 0o644)
		}
		return c, nil
	}
	if err != nil {
		return c, err
	}
	defer f.Close()
	if err := Parse(bufio.NewScanner(f), &c); err != nil {
		return c, fmt.Errorf("%s：%w", path, err)
	}
	return c, nil
}

// Parse 解析單層 YAML 到 c。
func Parse(sc *bufio.Scanner, c *Config) error {
	v := reflect.ValueOf(c).Elem()
	fields := map[string]reflect.Value{}
	for i := 0; i < v.NumField(); i++ {
		fields[v.Type().Field(i).Tag.Get("yaml")] = v.Field(i)
	}
	ln := 0
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, val, ok := strings.Cut(line, ":")
		if !ok {
			return fmt.Errorf("第 %d 行格式錯誤（應為 key: value）", ln)
		}
		k = strings.TrimSpace(k)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		} else if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		fv, ok := fields[k]
		if !ok {
			return fmt.Errorf("第 %d 行：未知的設定 %q", ln, k)
		}
		switch fv.Kind() {
		case reflect.String:
			fv.SetString(val)
		case reflect.Int:
			n, err := strconv.Atoi(val)
			if err != nil {
				return fmt.Errorf("第 %d 行：%s 必須是整數", ln, k)
			}
			fv.SetInt(int64(n))
		case reflect.Bool:
			b, err := strconv.ParseBool(val)
			if err != nil {
				switch strings.ToLower(val) {
				case "yes", "on":
					b = true
				case "no", "off":
					b = false
				default:
					return fmt.Errorf("第 %d 行：%s 必須是 true/false", ln, k)
				}
			}
			fv.SetBool(b)
		}
	}
	return sc.Err()
}

// Template 產生含說明的設定檔內容。
func Template(c Config) string {
	q := strconv.Quote
	return fmt.Sprintf(`# srpm-rebuild 設定檔（修改後重新啟動服務生效）

# Web 服務綁定位址
listen: %s

# 容器引擎：auto（podman 優先，docker 備援）/ podman / docker
engine: %s
# 手動指定 Docker 相容 API 的 unix socket 路徑（留空 = 自動偵測）
socket: ""

# 同時執行的 job 數
max_parallel: %d
# 每個編譯容器的 CPU 與記憶體上限（0 = 不限制）
cpus: %d
memory_mb: %d
# 單一 job 最長執行時間（分鐘）
build_timeout_min: %d
# 上傳大小上限（MB）
max_upload_mb: %d

# base image 空間上限（GB，0 = 不限制）；超過時依最後使用時間（LRU）自動清理
image_space_limit_gb: %d
# 「最新小版本」（尚未進 vault）的 base image 幾天後自動重建（0 = 不自動）
latest_rebuild_days: %d
# job 目錄保留筆數與天數（0 = 不限制）
job_keep_count: %d
job_keep_days: %d
# 是否使用 dnf 快取 volume（加快重複編譯，會佔用空間）
dnf_cache: %t

# 環境檢測用的極小 image
test_image: %s
# 剩餘空間低於多少 GB 時警告
disk_warn_gb: %d

# EPEL 位址（{arch} 會換成 x86_64 / aarch64）
epel7_url: %s
epel8_url: %s
epel9_url: %s

# 額外的 OS 版本（逗號分隔），例如 "rocky-9.9,alma-9.9"
extra_versions: ""
`, c.Listen, c.Engine, c.MaxParallel, c.CPUs, c.MemoryMB, c.BuildTimeoutMin, c.MaxUploadMB,
		c.ImageSpaceLimitGB, c.LatestRebuildDays, c.JobKeepCount, c.JobKeepDays, c.DnfCache,
		q(c.TestImage), c.DiskWarnGB, q(c.EPEL7URL), q(c.EPEL8URL), q(c.EPEL9URL))
}
