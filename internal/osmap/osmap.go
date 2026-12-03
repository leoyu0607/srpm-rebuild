// Package osmap 定義支援的目標 OS 版本、對應的 image、repo 設定與 base image 配方。
package osmap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// RecipeVersion 改變時所有 base image 都會重建。
const RecipeVersion = "2"

// Target 是一個可選的目標 OS 小版本。
type Target struct {
	Key         string `json:"key"`          // 例如 rocky-8.6、rhel-8.6、centos-7.9
	Distro      string `json:"distro"`       // centos / rocky / alma / rhel
	Major       int    `json:"major"`        // 7 / 8 / 9
	Minor       string `json:"minor"`        // 例如 8.6
	Label       string `json:"label"`        // 介面顯示名稱
	BuildDistro string `json:"build_distro"` // 實際用來編譯的發行版（rhel → rocky）
}

// Distros 介面上的發行版選單順序與名稱。
var Distros = []struct{ Key, Label string }{
	{"centos", "CentOS"},
	{"rocky", "Rocky Linux"},
	{"alma", "AlmaLinux"},
	{"rhel", "RHEL"},
}

// Arches 支援的架構。
var Arches = []string{"x86_64", "aarch64"}

var minors = map[string][]string{
	"centos": {"7.9"},
	"rocky":  {"8.4", "8.5", "8.6", "8.7", "8.8", "8.9", "8.10", "9.0", "9.1", "9.2", "9.3", "9.4", "9.5", "9.6", "9.7", "9.8"},
	"alma":   {"8.4", "8.5", "8.6", "8.7", "8.8", "8.9", "8.10", "9.0", "9.1", "9.2", "9.3", "9.4", "9.5", "9.6", "9.7", "9.8"},
}

func distroLabel(d string) string {
	for _, x := range Distros {
		if x.Key == d {
			return x.Label
		}
	}
	return d
}

func newTarget(distro, minor string) (Target, error) {
	maj, _, _ := strings.Cut(minor, ".")
	m, err := strconv.Atoi(maj)
	if err != nil || !strings.Contains(minor, ".") {
		return Target{}, fmt.Errorf("版本格式錯誤：%s", minor)
	}
	t := Target{Key: distro + "-" + minor, Distro: distro, Major: m, Minor: minor, BuildDistro: distro}
	switch distro {
	case "centos":
		if minor != "7.9" {
			return Target{}, fmt.Errorf("CentOS 只支援 7.9")
		}
		t.Label = "CentOS 7.9"
	case "rocky", "alma":
		if m < 8 {
			return Target{}, fmt.Errorf("%s 不支援 %s", distroLabel(distro), minor)
		}
		t.Label = distroLabel(distro) + " " + minor
	case "rhel":
		if m < 8 {
			return Target{}, fmt.Errorf("RHEL 7 請改選 CentOS 7.9")
		}
		t.BuildDistro = "rocky"
		t.Label = fmt.Sprintf("RHEL %s（以 Rocky %s 編譯）", minor, minor)
	default:
		return Target{}, fmt.Errorf("不支援的發行版：%s", distro)
	}
	return t, nil
}

// Catalog 是目標清單（內建 + 設定檔的 extra_versions）。
type Catalog struct {
	targets []Target
	byKey   map[string]Target
}

// NewCatalog 建立清單；extra 為逗號分隔的額外版本（例如 "rocky-9.9"）。
func NewCatalog(extra string) (*Catalog, error) {
	c := &Catalog{byKey: map[string]Target{}}
	add := func(t Target) {
		if _, dup := c.byKey[t.Key]; !dup {
			c.byKey[t.Key] = t
			c.targets = append(c.targets, t)
		}
	}
	for _, d := range []string{"centos", "rocky", "alma"} {
		for _, m := range minors[d] {
			t, _ := newTarget(d, m)
			add(t)
			if d == "rocky" {
				r, _ := newTarget("rhel", m)
				add(r)
			}
		}
	}
	var errs []string
	for _, k := range strings.Split(extra, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		d, m, ok := strings.Cut(k, "-")
		if !ok {
			errs = append(errs, k)
			continue
		}
		t, err := newTarget(d, m)
		if err != nil {
			errs = append(errs, k+"："+err.Error())
			continue
		}
		add(t)
		if d == "rocky" {
			r, _ := newTarget("rhel", m)
			add(r)
		}
	}
	sort.SliceStable(c.targets, func(i, j int) bool {
		a, b := c.targets[i], c.targets[j]
		if a.Distro != b.Distro {
			return distroOrder(a.Distro) < distroOrder(b.Distro)
		}
		return versionLess(a.Minor, b.Minor)
	})
	if len(errs) > 0 {
		return c, fmt.Errorf("extra_versions 有無法辨識的項目：%s", strings.Join(errs, "、"))
	}
	return c, nil
}

func distroOrder(d string) int {
	for i, x := range Distros {
		if x.Key == d {
			return i
		}
	}
	return 99
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

// List 傳回所有目標。
func (c *Catalog) List() []Target { return c.targets }

// Lookup 以 key 查詢目標。
func (c *Catalog) Lookup(key string) (Target, bool) {
	t, ok := c.byKey[strings.ToLower(strings.TrimSpace(key))]
	return t, ok
}

// PkgMgr 傳回目標使用的套件管理器（yum 或 dnf）。
func (t Target) PkgMgr() string {
	if t.Major <= 7 {
		return "yum"
	}
	return "dnf"
}

// ValidArch 檢查架構名稱。
func ValidArch(a string) bool {
	for _, x := range Arches {
		if x == a {
			return true
		}
	}
	return false
}

// Platform 把 rpm 架構轉為容器平台字串。
func Platform(arch string) string {
	if arch == "aarch64" {
		return "linux/arm64"
	}
	return "linux/amd64"
}

type repoDef struct{ ID, Name, URL string }

func (t Target) repos(arch string, vault bool) []repoDef {
	switch t.BuildDistro {
	case "centos":
		base := "https://vault.centos.org/7.9.2009"
		if arch != "x86_64" {
			base = "https://vault.centos.org/altarch/7.9.2009"
		}
		var out []repoDef
		for _, r := range []string{"os", "updates", "extras"} {
			out = append(out, repoDef{"c7-" + r, "CentOS 7.9 " + r, fmt.Sprintf("%s/%s/%s/", base, r, arch)})
		}
		return out
	}
	extra := "PowerTools"
	if t.Major >= 9 {
		extra = "CRB"
	}
	var out []repoDef
	for _, r := range []string{"BaseOS", "AppStream", extra} {
		out = append(out, repoDef{strings.ToLower(r), fmt.Sprintf("%s %s %s", distroLabel(t.BuildDistro), t.Minor, r), t.repoURL(r, arch, vault)})
	}
	return out
}

func (t Target) repoURL(repo, arch string, vault bool) string {
	switch {
	case t.BuildDistro == "rocky" && vault:
		return fmt.Sprintf("https://dl.rockylinux.org/vault/rocky/%s/%s/%s/os/", t.Minor, repo, arch)
	case t.BuildDistro == "rocky":
		return fmt.Sprintf("https://dl.rockylinux.org/pub/rocky/%s/%s/%s/os/", t.Minor, repo, arch)
	case t.BuildDistro == "alma" && vault:
		return fmt.Sprintf("https://vault.almalinux.org/%s/%s/%s/os/", t.Minor, repo, arch)
	case t.BuildDistro == "alma":
		return fmt.Sprintf("https://repo.almalinux.org/almalinux/%s/%s/%s/os/", t.Minor, repo, arch)
	}
	return ""
}

// Images 傳回優先使用的官方 image 與找不到小版本 tag 時的備援（主版本 tag）。
func (t Target) Images() (primary, fallback string) {
	switch t.BuildDistro {
	case "centos":
		return "docker.io/library/centos:7", ""
	case "rocky":
		return "docker.io/rockylinux/rockylinux:" + t.Minor, "docker.io/rockylinux/rockylinux:" + strconv.Itoa(t.Major)
	case "alma":
		return "docker.io/library/almalinux:" + t.Minor, "docker.io/library/almalinux:" + strconv.Itoa(t.Major)
	}
	return "", ""
}

// ProbeVault 判斷該小版本的 repo 是否已移到 vault（vault 內容固定不變）。
// CentOS 7 一律為 vault。找不到任何 repo 時回傳錯誤。
func ProbeVault(ctx context.Context, hc *http.Client, t Target, arch string) (bool, error) {
	if t.BuildDistro == "centos" {
		return true, nil
	}
	probe := func(u string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, u+"repodata/repomd.xml", nil)
		if err != nil {
			return 0, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	vu := t.repoURL("BaseOS", arch, true)
	code, err := probe(vu)
	if err != nil {
		return false, fmt.Errorf("無法連線到 repo（%s）：%w", vu, err)
	}
	if code == http.StatusOK {
		return true, nil
	}
	cu := t.repoURL("BaseOS", arch, false)
	code2, err := probe(cu)
	if err != nil {
		return false, fmt.Errorf("無法連線到 repo（%s）：%w", cu, err)
	}
	if code2 == http.StatusOK {
		return false, nil
	}
	return false, fmt.Errorf("%s（%s）在 vault 與正式 repo 都找不到（HTTP %d / %d）", t.Label, arch, code, code2)
}

// Recipe 是建立 base image 的完整配方，內容的 hash 決定 image tag。
type Recipe struct {
	Target        Target `json:"target"`
	Arch          string `json:"arch"`
	Vault         bool   `json:"vault"`
	Image         string `json:"image"`
	FallbackImage string `json:"fallback_image"`
	RepoFile      string `json:"-"`
	SetupScript   string `json:"-"` // 在官方 image 中執行：設定 repo、distro-sync → commit 為 target image
	ToolsScript   string `json:"-"` // 在 target image 中執行：安裝編譯工具 → commit 為 base image
	Hash          string `json:"hash"`
}

// NewRecipe 產生配方。epelURL 可含 {arch}。
func NewRecipe(t Target, arch string, vault bool, epelURL string) Recipe {
	r := Recipe{Target: t, Arch: arch, Vault: vault}
	r.Image, r.FallbackImage = t.Images()

	expire := "never"
	if !vault {
		expire = "1d"
	}
	var b strings.Builder
	b.WriteString("# 由 srpm-rebuild 產生\n")
	for _, rp := range t.repos(arch, vault) {
		fmt.Fprintf(&b, "\n[%s]\nname=%s\nbaseurl=%s\nenabled=1\ngpgcheck=${GPG}\ngpgkey=${KEYS}\nmetadata_expire=%s\n", rp.ID, rp.Name, rp.URL, expire)
	}
	if epelURL != "" {
		fmt.Fprintf(&b, "\n[epel]\nname=EPEL %d\nbaseurl=%s\nenabled=0\ngpgcheck=0\nskip_if_unavailable=1\nmetadata_expire=1d\n", t.Major, strings.ReplaceAll(epelURL, "{arch}", arch))
	}
	r.RepoFile = b.String()

	pm := t.PkgMgr()
	conf := "/etc/dnf/dnf.conf"
	sync := "dnf -y distro-sync --allowerasing"
	tools := "rpm-build redhat-rpm-config dnf-plugins-core gcc gcc-c++ make which tar gzip bzip2 xz unzip patch findutils diffutils cpio file"
	if pm == "yum" {
		conf = "/etc/yum.conf"
		sync = "yum -y distro-sync"
		tools = "rpm-build redhat-rpm-config yum-utils gcc gcc-c++ make which tar gzip bzip2 xz unzip patch findutils diffutils cpio file"
	}
	r.SetupScript = fmt.Sprintf(`set -euo pipefail
echo "@@SR step repo"
# 使用獨立的 reposdir：distro-sync 升級 *-repos 套件時放回的官方 repo 檔不會生效
rm -f /etc/yum.repos.d/*.repo
mkdir -p /etc/srpm-rebuild/repos.d
KEYS=$(ls /etc/pki/rpm-gpg/RPM-GPG-KEY-* 2>/dev/null | sed 's#^#file://#' | tr '\n' ' ' || true)
GPG=1; [ -z "$KEYS" ] && GPG=0
cat > /etc/srpm-rebuild/repos.d/srpm-rebuild.repo <<EOF
%sEOF
CONF=%s
sed -i -e '/^tsflags=nodocs/d' -e '/^reposdir=/d' "$CONF"
sed -i 's|^\[main\]|[main]\nreposdir=/etc/srpm-rebuild/repos.d|' "$CONF"
grep -q '^reposdir=/etc/srpm-rebuild/repos.d' "$CONF" || { echo "無法設定 reposdir"; exit 1; }
cat /etc/srpm-rebuild/repos.d/srpm-rebuild.repo
echo "@@SR step sync"
%s
%s makecache
%s clean packages
echo "@@SR ok"
`, r.RepoFile, conf, sync, pm, pm)
	r.ToolsScript = fmt.Sprintf(`set -euo pipefail
echo "@@SR step tools"
%s -y install %s
%s clean packages
mkdir -p /work
echo "@@SR ok"
`, pm, tools, pm)

	h := sha256.New()
	fmt.Fprintf(h, "v=%s\nos=%s\narch=%s\nimage=%s\n", RecipeVersion, t.BuildDistro+"-"+t.Minor, arch, r.Image)
	h.Write([]byte(r.SetupScript))
	h.Write([]byte(r.ToolsScript))
	r.Hash = hex.EncodeToString(h.Sum(nil))[:12]
	return r
}

// Slug 例如 rocky-8.6-x86_64（RHEL 與 Rocky 共用）。
func (r Recipe) Slug() string { return r.Target.BuildDistro + "-" + r.Target.Minor + "-" + r.Arch }

// BaseRepo / TargetRepo 是 image 的 repository 名稱。
const (
	BaseRepo   = "srpm-rebuild/base"
	TargetRepo = "srpm-rebuild/target"
)

// Tag 是 base 與 target image 共用的 tag。
func (r Recipe) Tag() string { return r.Slug() + "-" + r.Hash }

// BaseImage 是含編譯工具的 image。
func (r Recipe) BaseImage() string { return BaseRepo + ":" + r.Tag() }

// TargetImage 是只設定好 repo 的乾淨目標環境（安裝驗證用）。
func (r Recipe) TargetImage() string { return TargetRepo + ":" + r.Tag() }

// SplitTag 把 tag（rocky-8.6-x86_64-<hash>）拆成 slug 與 hash。
func SplitTag(tag string) (slug, hash string) {
	i := strings.LastIndexByte(tag, '-')
	if i < 0 {
		return tag, ""
	}
	return tag[:i], tag[i+1:]
}
