package osmap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCatalog(t *testing.T) {
	c, err := NewCatalog("rocky-9.9, alma-10.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"centos-7.9", "rocky-8.6", "rhel-8.6", "alma-9.4", "rocky-9.9", "rhel-9.9", "alma-10.0"} {
		if _, ok := c.Lookup(k); !ok {
			t.Errorf("找不到 %s", k)
		}
	}
	rh, _ := c.Lookup("rhel-8.6")
	if rh.BuildDistro != "rocky" || !strings.Contains(rh.Label, "以 Rocky 8.6 編譯") {
		t.Errorf("RHEL 對應錯誤：%+v", rh)
	}
	// 排序：8.10 應在 8.9 之後
	var idx9, idx10 int
	for i, x := range c.List() {
		switch x.Key {
		case "rocky-8.9":
			idx9 = i
		case "rocky-8.10":
			idx10 = i
		}
	}
	if idx10 < idx9 {
		t.Error("8.10 排在 8.9 前面")
	}
	if _, err := NewCatalog("foo-1.0"); err == nil {
		t.Error("不合法的 extra_versions 應回報錯誤")
	}
}

func TestRecipeHash(t *testing.T) {
	c, _ := NewCatalog("")
	rocky, _ := c.Lookup("rocky-8.6")
	rhel, _ := c.Lookup("rhel-8.6")
	a := NewRecipe(rocky, "x86_64", true, "")
	b := NewRecipe(rhel, "x86_64", true, "")
	if a.Tag() != b.Tag() {
		t.Errorf("RHEL 應與 Rocky 共用 base：%s vs %s", a.Tag(), b.Tag())
	}
	if a.Hash != NewRecipe(rocky, "x86_64", true, "").Hash {
		t.Error("相同配方 hash 不穩定")
	}
	cur := NewRecipe(rocky, "x86_64", false, "")
	if cur.Hash == a.Hash {
		t.Error("vault 與正式 repo 應產生不同的 hash")
	}
	if !strings.Contains(a.RepoFile, "https://dl.rockylinux.org/vault/rocky/8.6/PowerTools/x86_64/os/") {
		t.Errorf("repo 檔缺少 PowerTools：\n%s", a.RepoFile)
	}
	r9, _ := c.Lookup("alma-9.2")
	if !strings.Contains(NewRecipe(r9, "aarch64", true, "").RepoFile, "https://vault.almalinux.org/9.2/CRB/aarch64/os/") {
		t.Error("Alma 9 應使用 CRB")
	}
	c7, _ := c.Lookup("centos-7.9")
	r := NewRecipe(c7, "x86_64", true, "https://x/{arch}/")
	if !strings.Contains(r.SetupScript, "yum -y distro-sync") || !strings.Contains(r.RepoFile, "https://x/x86_64/") {
		t.Error("CentOS 7 配方錯誤")
	}
	if slug, hash := SplitTag(a.Tag()); slug != "rocky-8.6-x86_64" || hash != a.Hash {
		t.Errorf("SplitTag = %s %s", slug, hash)
	}
}

func TestProbeVault(t *testing.T) {
	var vaultOK bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/vault/") && !vaultOK {
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	hc := srv.Client()
	hc.Transport = rewrite{srv.URL, hc.Transport}
	c, _ := NewCatalog("")
	tg, _ := c.Lookup("rocky-9.8")
	v, err := ProbeVault(context.Background(), hc, tg, "x86_64")
	if err != nil || v {
		t.Fatalf("最新版應使用正式 repo：v=%v err=%v", v, err)
	}
	vaultOK = true
	v, err = ProbeVault(context.Background(), hc, tg, "x86_64")
	if err != nil || !v {
		t.Fatalf("已進 vault：v=%v err=%v", v, err)
	}
}

type rewrite struct {
	base string
	rt   http.RoundTripper
}

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	u := *req.URL
	nu, _ := req.URL.Parse(r.base + u.Path)
	req2 := req.Clone(req.Context())
	req2.URL = nu
	req2.Host = nu.Host
	return r.rt.RoundTrip(req2)
}
