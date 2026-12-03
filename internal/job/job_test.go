package job

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/config"
	"github.com/leoyu0607/srpm-rebuild/internal/engine"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/rpm"
	"github.com/leoyu0607/srpm-rebuild/internal/specedit"
	"github.com/leoyu0607/srpm-rebuild/internal/store"
)

func TestParsePkgLine(t *testing.T) {
	p, ok := ParsePkgLine("  Installing       : gcc-8.5.0-10.el8.x86_64                         28/45 ")
	if !ok || p.Phase != "install" || p.Current != 28 || p.Total != 45 || p.Package != "gcc-8.5.0-10.el8.x86_64" {
		t.Fatalf("dnf: %+v %v", p, ok)
	}
	p, ok = ParsePkgLine("  Installing : 1:openssl-devel-1.0.2k-26.el7_9.x86_64      3/10")
	if !ok || p.Package != "openssl-devel-1.0.2k-26.el7_9.x86_64" {
		t.Fatalf("yum: %+v", p)
	}
	p, ok = ParsePkgLine("(3/45): gcc-8.5.0-10.el8.x86_64.rpm      12 MB/s |  23 MB     00:01")
	if !ok || p.Phase != "download" || p.Current != 3 {
		t.Fatalf("download: %+v", p)
	}
	if p, ok = ParsePkgLine("  Verifying        : gcc-8.5.0-10.el8.x86_64    1/45"); !ok || p.Phase != "verify" {
		t.Fatalf("verify: %+v", p)
	}
	if _, ok := ParsePkgLine("Complete!"); ok {
		t.Fatal("不應匹配")
	}
}

func TestParseRpmbuildPhase(t *testing.T) {
	for line, want := range map[string]string{
		"Executing(%prep): /bin/sh -e /var/tmp/rpm-tmp.abc":  "%prep",
		"Executing(%build): /bin/sh -e /var/tmp/rpm-tmp.abc": "%build",
		"Executing(%check): /bin/sh -e /var/tmp/rpm-tmp.abc": "%check",
		"Processing files: openssh-9.9p1-1.el8.x86_64":       "打包",
	} {
		if got, ok := ParseRpmbuildPhase(line); !ok || got != want {
			t.Errorf("%q → %q", line, got)
		}
	}
}

func TestScriptsSyntax(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("沒有 bash")
	}
	opts := Options{EPEL: true, NoCheck: true, ExtraBuildRequires: []string{"pam-devel", "pkgconfig(x)"}, Defines: []string{"dist .el8", "foo 'quoted' $x"}, With: []string{"gssapi"}, Without: []string{"tests"}}
	for _, pm := range []string{"dnf", "yum"} {
		c := scriptCtx{PM: pm, SRPM: "a b'c.src.rpm", Spec: "x.spec", Opts: opts, HasExtra: true}
		for name, s := range map[string]string{"analysis": analysisScript(c), "build": buildScript(c), "verify": verifyScript(c)} {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(s)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s/%s 語法錯誤：%v\n%s", pm, name, err, out)
			}
		}
	}
	// 參數展開結果
	out, err := exec.Command(bash, "-c", "DEFS=("+rpmDefines(opts)+"); printf '[%s]' \"${DEFS[@]}\"").Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "[--define][dist .el8][--define][foo 'quoted' $x][--define][_with_gssapi --with-gssapi][--define][_without_tests --without-tests]"
	if string(out) != want {
		t.Errorf("DEFS = %s", out)
	}
}

func TestRecipeScriptsSyntax(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("沒有 bash")
	}
	cat, _ := osmap.NewCatalog("")
	for _, k := range []string{"centos-7.9", "rocky-8.6", "alma-9.4"} {
		tg, _ := cat.Lookup(k)
		r := osmap.NewRecipe(tg, "x86_64", true, "https://e/{arch}/")
		for _, s := range []string{r.SetupScript, r.ToolsScript} {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(s)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s 語法錯誤：%v\n%s", k, err, out)
			}
		}
	}
}

// ---- 以假的容器 API 跑完整流程 ----

type fakeEngine struct {
	mu         sync.Mutex
	images     map[string]bool
	containers map[string]map[string]any
	pulls      []string
	commits    []string
	seq        int
	verifyFail bool
	lastBuild  string
}

func frame(s string) []byte {
	b := make([]byte, 8+len(s))
	b[0] = 1
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	copy(b[8:], s)
	return b
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/"+engine.APIVersion)
	q := r.URL.Query()
	switch {
	case p == "/images/create":
		ref := q.Get("fromImage") + ":" + q.Get("tag")
		f.pulls = append(f.pulls, ref)
		f.images[ref] = true
		w.Write([]byte(`{"status":"Downloading","id":"l1","progressDetail":{"current":5,"total":10}}` + "\n" + `{"status":"Download complete","id":"l1"}` + "\n"))
	case strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json") && r.Method == "GET" && p != "/images/json":
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		if f.images[name] {
			json.NewEncoder(w).Encode(map[string]any{"Id": name})
			return
		}
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"image not known"}`))
	case p == "/images/json":
		var list []map[string]any
		for name := range f.images {
			list = append(list, map[string]any{"Id": name, "RepoTags": []string{"localhost/" + name}, "Size": 1 << 30, "Created": time.Now().Unix()})
		}
		json.NewEncoder(w).Encode(list)
	case p == "/containers/create":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.seq++
		id := "c" + string(rune('0'+f.seq))
		f.containers[id] = body
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	case strings.HasSuffix(p, "/start"):
		w.WriteHeader(204)
	case strings.HasSuffix(p, "/logs"):
		id := strings.Split(p, "/")[2]
		w.Write(frame(f.script(f.containers[id])))
	case strings.HasSuffix(p, "/wait"):
		w.Write([]byte(`{"StatusCode":0}`))
	case p == "/commit":
		ref := q.Get("repo") + ":" + q.Get("tag")
		f.commits = append(f.commits, ref)
		f.images[ref] = true
		w.Write([]byte(`{"Id":"x"}`))
	case strings.HasPrefix(p, "/containers/") && r.Method == "DELETE":
		w.WriteHeader(204)
	case p == "/system/df":
		w.Write([]byte(`{"Volumes":[]}`))
	default:
		w.WriteHeader(404)
	}
}

// script 依容器執行的腳本內容產生假輸出，並模擬對 /work 的檔案操作。
func (f *fakeEngine) script(body map[string]any) string {
	cmd := body["Cmd"].([]any)
	s := cmd[len(cmd)-1].(string)
	var work string
	if hc, ok := body["HostConfig"].(map[string]any); ok {
		if binds, ok := hc["Binds"].([]any); ok && len(binds) > 0 {
			b := binds[0].(string)
			work = b[:strings.LastIndex(b, ":/work")]
		}
	}
	switch {
	case strings.Contains(s, `"@@SR step repo"`):
		return "@@SR step repo\n@@SR step sync\n  Upgrading : glibc-2.28-1.el8.x86_64   1/2\n@@SR ok\n"
	case strings.Contains(s, `"@@SR step tools"`):
		return "@@SR step tools\n(1/2): gcc.rpm 1 MB/s\n  Installing : gcc-8.5.0-1.el8.x86_64   1/2\n  Installing : make-4.2-1.el8.x86_64   2/2\n@@SR ok\n"
	case strings.Contains(s, `"@@SR step extract"`):
		os.MkdirAll(filepath.Join(work, "rpmbuild", "SPECS"), 0o755)
		os.WriteFile(filepath.Join(work, "rpmbuild", "SPECS", "demo.spec"),
			[]byte("Name: demo\nVersion: 1.0\nRelease: 1%{?dist}\nBuildRequires: openssl-devel >= 1:3.0, zlib-devel\nBuildRequires: nosuch-devel\nBuildRequires: /bin/login\n"), 0o644)
		return "@@SR step extract\n@@SR spec demo.spec\n@@SR step buildrequires\n@@SR step repoquery\n@@SR progress 1 3\n" +
			"@@SR dep\topenssl-devel >= 1:3.0\tversion\topenssl-devel-1:1.1.1k-7.el8_6\n" +
			"@@SR dep\tzlib-devel\tok\tzlib-devel-1.2.11-18.el8\n" +
			"@@SR dep\tnosuch-devel\tmissing\t\n" +
			"@@SR dep\t/bin/login\tusrmove\tutil-linux-2.32.1-46.el8\n" +
			"@@SR dep\tpam-devel\tok\tpam-devel-1.3.1-25.el8\n@@SR ok\n"
	case strings.Contains(s, `"@@SR step deps"`):
		f.lastBuild = s
		os.MkdirAll(filepath.Join(work, "out"), 0o755)
		os.WriteFile(filepath.Join(work, "out", "demo-1.0-1.el8.ai3.x86_64.rpm"), []byte("rpm"), 0o644)
		os.WriteFile(filepath.Join(work, "out", "demo-1.0-1.el8.ai3.src.rpm"), []byte("srpm"), 0o644)
		return "@@SR step deps\n  Installing : openssl-devel-1.1.1k-7.el8.x86_64   1/1\n@@SR step rpmbuild\nExecuting(%prep): /bin/sh -e x\nExecuting(%build): /bin/sh -e x\nWrote: /work/rpmbuild/RPMS/x86_64/demo.rpm\n@@SR ok\n"
	case strings.Contains(s, "--assumeno"):
		if f.verifyFail {
			return "@@SR step verify\n==> 試裝： ./demo-1.0-1.el8.ai3.x86_64.rpm\nError:\n Problem: conflicting requests\n  - nothing provides libssl.so.3()(64bit) needed by demo\n@@SR verify fail\n"
		}
		return "@@SR step verify\n==> 試裝： ./demo-1.0-1.el8.ai3.x86_64.rpm\nOperation aborted.\n@@SR verify ok\n"
	}
	return ""
}

func setup(t *testing.T) (*Manager, *fakeEngine) {
	sockDir, _ := os.MkdirTemp("", "fe")
	sock := filepath.Join(sockDir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("不支援 unix socket")
	}
	fe := &fakeEngine{images: map[string]bool{}, containers: map[string]map[string]any{}}
	srv := &http.Server{Handler: fe}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); os.RemoveAll(sockDir) })

	cfg := config.Default()
	cfg.ImageSpaceLimitGB = 0
	st, _ := store.Open(t.TempDir())
	cat, _ := osmap.NewCatalog("")
	m := NewManager(cfg, st, cat)
	m.SetEngine(engine.New(sock))
	// 不連網：預先填好 vault 判斷結果
	m.Bases.probes["rocky-8.6-x86_64"] = probeEntry{vault: true, at: time.Now()}
	return m, fe
}

func srpmBytes() []byte {
	var b bytes.Buffer
	rpm.WriteMinimal(&b, rpm.MinimalSpec{Source: true, Name: "demo", Version: "1.0", Release: "1", Arch: "x86_64",
		Requires: []rpm.Dependency{{Name: "openssl-devel", Flags: rpm.SenseGreater | rpm.SenseEqual, Version: "1:3.0"}},
		Files:    []string{"demo.spec", "demo-1.0.tar.gz"}})
	return b.Bytes()
}

func TestEndToEnd(t *testing.T) {
	m, fe := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	j, err := m.Create(Upload{Name: "../../demo-1.0-1.src.rpm", R: bytes.NewReader(srpmBytes())}, nil,
		Options{OS: "rhel-8.6", Arch: "x86_64", ReleaseSuffix: ".ai3", ExtraBuildRequires: []string{"pam-devel", " ", "pam-devel"}})
	if err != nil {
		t.Fatal(err)
	}
	if j.SRPM.File != "demo-1.0-1.src.rpm" {
		t.Errorf("檔名未清理：%s", j.SRPM.File)
	}
	var events []string
	j = m.WaitDone(ctx, j.ID, func(e Event) { events = append(events, e.Type) })
	if j.State != StateAwaitingConfirm {
		t.Fatalf("state=%s err=%s", j.State, j.Error)
	}
	fe.mu.Lock()
	pulls, commits := append([]string(nil), fe.pulls...), append([]string(nil), fe.commits...)
	fe.mu.Unlock()
	if len(pulls) != 1 || pulls[0] != "docker.io/rockylinux/rockylinux:8.6" {
		t.Errorf("pulls = %v", pulls)
	}
	if len(commits) != 2 || !strings.HasPrefix(commits[0], "srpm-rebuild/target:rocky-8.6-x86_64-") || !strings.HasPrefix(commits[1], "srpm-rebuild/base:") {
		t.Errorf("commits = %v", commits)
	}
	if j.stage("pull") == nil || j.stage("tools").Status != StageDone || j.stage("tools").Total != 2 {
		t.Errorf("env stages 錯誤：%+v", j.stage("tools"))
	}
	a := j.Analysis
	if a == nil || len(a.Items) != 5 || a.Issues != 3 || a.Items[0].Suggest != specedit.Relax || a.Items[0].Name != "openssl-devel" {
		t.Fatalf("analysis = %+v", a)
	}
	if a.Items[3].Status != DepUsrMove || a.Items[3].Suggest != specedit.UsrMove || a.Items[3].Available == "" {
		t.Errorf("/bin/login 應建議改用 /usr 路徑：%+v", a.Items[3])
	}
	if !a.Items[4].Added || a.Items[0].Added {
		t.Errorf("額外 BuildRequires 標記錯誤：%+v", a.Items)
	}
	if got := j.Options.ExtraBuildRequires; len(got) != 1 || got[0] != "pam-devel" {
		t.Errorf("額外 BuildRequires 應去重與去空白：%v", got)
	}

	// 第二個 job 應沿用 base，不再 pull / commit
	j2, err := m.Create(Upload{Name: "demo.src.rpm", R: bytes.NewReader(srpmBytes())}, nil, Options{OS: "rocky-8.6"})
	if err != nil {
		t.Fatal(err)
	}
	j2 = m.WaitDone(ctx, j2.ID, func(Event) {})
	fe.mu.Lock()
	np, nc := len(fe.pulls), len(fe.commits)
	fe.mu.Unlock()
	if j2.State != StateAwaitingConfirm || np != 1 || nc != 2 || j2.stage("pull") != nil {
		t.Fatalf("第二次應沿用 base：state=%s pulls=%d commits=%d", j2.State, np, nc)
	}
	if !strings.Contains(strings.Join(m.LogTail(j2.ID, 50), "\n"), "使用既有的環境") {
		t.Error("log 應顯示沿用既有環境")
	}

	// 確認並編譯
	if err := m.Confirm(j.ID, ConfirmRequest{Decisions: map[string]specedit.Action{
		"openssl-devel": specedit.Relax, "nosuch-devel": specedit.Remove, "/bin/login": specedit.UsrMove, "pam-devel": specedit.Remove}}); err != nil {
		t.Fatal(err)
	}
	j = m.WaitDone(ctx, j.ID, func(Event) {})
	if j.State != StateDone || j.Verify == nil || !j.Verify.OK {
		t.Fatalf("state=%s err=%s verify=%+v", j.State, j.Error, j.Verify)
	}
	spec, _ := os.ReadFile(filepath.Join(m.st.JobDir(j.ID), "rpmbuild", "SPECS", "demo.spec"))
	if !strings.Contains(string(spec), "BuildRequires: openssl-devel, zlib-devel") || !strings.Contains(string(spec), "Release: 1%{?dist}.ai3") ||
		strings.Contains(string(spec), "\nBuildRequires: nosuch-devel") || !strings.Contains(string(spec), "\nBuildRequires: /usr/bin/login") {
		t.Errorf("spec 未正確修改：\n%s", spec)
	}
	if len(j.SpecNotFound) != 0 {
		t.Errorf("額外加入的相依不應出現在「spec 中找不到」：%v", j.SpecNotFound)
	}
	fe.mu.Lock()
	lb := fe.lastBuild
	fe.mu.Unlock()
	if !strings.Contains(lb, "EXTRABR=('pam-devel')") || !strings.Contains(lb, "@@SR fail extrabr") {
		t.Errorf("編譯腳本應安裝額外 BuildRequires")
	}
	kinds := map[string]int{}
	for _, a := range j.Artifacts {
		kinds[a.Kind]++
	}
	if kinds["rpm"] != 1 || kinds["srpm"] != 1 || kinds["log"] != 1 || kinds["report"] != 1 {
		t.Errorf("artifacts = %+v", j.Artifacts)
	}
	if p, ok := m.ArtifactPath(j.ID, "demo-1.0-1.el8.ai3.src.rpm"); !ok || !strings.HasSuffix(p, filepath.Join("out", "demo-1.0-1.el8.ai3.src.rpm")) {
		t.Errorf("ArtifactPath = %s", p)
	}
	if _, ok := m.ArtifactPath(j.ID, "../job.json"); ok {
		t.Error("不在清單中的檔名不應可下載")
	}
	if j.stage("rpmbuild").Status != StageDone || m.st.LastDuration("demo|rocky-8.6-x86_64") <= 0 {
		t.Error("rpmbuild 時間未記錄")
	}

	// 重新編譯，這次驗證失敗
	fe.mu.Lock()
	fe.verifyFail = true
	fe.mu.Unlock()
	if err := m.Confirm(j.ID, ConfirmRequest{ExtraBuildRequires: &[]string{"bad dep >= 1"}}); err == nil {
		t.Fatal("不合法的額外 BuildRequires 應拒絕")
	}
	if err := m.Confirm(j.ID, ConfirmRequest{ExtraBuildRequires: &[]string{"zstd-devel", "pkgconfig(openssl)"}}); err != nil {
		t.Fatal(err)
	}
	j = m.WaitDone(ctx, j.ID, func(Event) {})
	fe.mu.Lock()
	lb = fe.lastBuild
	fe.mu.Unlock()
	if !strings.Contains(lb, "EXTRABR=('zstd-devel' 'pkgconfig(openssl)')") || len(j.Options.ExtraBuildRequires) != 2 {
		t.Errorf("重新編譯時應可改額外 BuildRequires：%v", j.Options.ExtraBuildRequires)
	}
	if j.State != StateDone || j.Verify.OK || len(j.Verify.Problems) == 0 || !strings.Contains(strings.Join(j.Verify.Problems, ""), "libssl.so.3") {
		t.Fatalf("驗證失敗應列出相依：%+v", j.Verify)
	}
	rep, _ := os.ReadFile(filepath.Join(m.st.JobDir(j.ID), "verify-report.txt"))
	if !strings.Contains(string(rep), "nothing provides libssl.so.3") {
		t.Errorf("報告缺少問題：%s", rep)
	}

	// 映像清單與使用中保護
	v, err := m.Bases.List(ctx, m.Engine())
	if err != nil || len(v.Images) != 1 || v.Images[0].Slug != "rocky-8.6-x86_64" {
		t.Fatalf("images = %+v err=%v", v, err)
	}
	m.Bases.Acquire(v.Images[0].Tag)
	if err := m.Bases.Delete(ctx, m.Engine(), v.Images[0].Tag); err == nil {
		t.Error("使用中的環境不應可刪除")
	}
	m.Bases.Release(v.Images[0].Tag)

	// 重啟後未完成的 job 標成失敗
	m.mu.Lock()
	m.jobs[j2.ID].State = StateBuilding
	m.mu.Unlock()
	m.save(m.jobs[j2.ID])
	m2 := NewManager(m.cfg, m.st, m.cat)
	if got := m2.Get(j2.ID); got.State != StateFailed || got.Error != "服務中斷" {
		t.Errorf("重啟後 state=%s err=%s", got.State, got.Error)
	}
}

func TestCreateRejectsBinary(t *testing.T) {
	m, _ := setup(t)
	var b bytes.Buffer
	rpm.WriteMinimal(&b, rpm.MinimalSpec{Name: "x", Version: "1", Release: "1", Arch: "x86_64"})
	if _, err := m.Create(Upload{Name: "x.src.rpm", R: &b}, nil, Options{OS: "rocky-8.6"}); err == nil || !strings.Contains(err.Error(), "二進位") {
		t.Fatalf("err = %v", err)
	}
	if _, err := m.Create(Upload{Name: "x.src.rpm", R: strings.NewReader("hello")}, nil, Options{OS: "rocky-8.6"}); err == nil {
		t.Fatal("非 RPM 應拒絕")
	}
	if _, err := m.Create(Upload{Name: "x.src.rpm", R: bytes.NewReader(srpmBytes())}, nil, Options{OS: "rocky-8.6", Defines: []string{"; rm -rf / x"}}); err == nil {
		t.Fatal("不合法的 define 應拒絕")
	}
	if ids := m.st.JobIDs(); len(ids) != 0 {
		t.Errorf("失敗時不應留下 job 目錄：%v", ids)
	}
}

func TestLRUCleanupKeepsInUse(t *testing.T) {
	m, fe := setup(t)
	m.Bases.cfg.ImageSpaceLimitGB = 1
	ctx := context.Background()
	now := time.Now()
	fe.mu.Lock()
	defer fe.mu.Unlock()
	for i, slug := range []string{"rocky-8.6-x86_64", "rocky-8.7-x86_64", "rocky-8.8-x86_64"} {
		tag := slug + "-abc"
		fe.images[osmap.BaseRepo+":"+tag] = true
		m.st.PutImage(store.ImageMeta{Tag: tag, Slug: slug, Created: now, LastUsed: now.Add(time.Duration(i) * time.Hour)})
	}
	fe.mu.Unlock()
	m.Bases.Acquire("rocky-8.6-x86_64-abc") // 最舊但使用中
	removed := m.Bases.Cleanup(ctx, m.Engine())
	if len(removed) != 2 || removed[0] != "rocky-8.7-x86_64-abc" || removed[1] != "rocky-8.8-x86_64-abc" {
		t.Fatalf("removed = %v", removed)
	}
	fe.mu.Lock()
}

func TestBuildHint(t *testing.T) {
	if h := BuildHint("kex.h:41:11: fatal error: openssl/core_names.h: No such file or directory"); !strings.Contains(h, "OpenSSL 3") {
		t.Errorf("OpenSSL 3：%q", h)
	}
	if h := BuildHint("foo.c:1:10: fatal error: zstd.h: No such file or directory"); !strings.Contains(h, "zstd.h") {
		t.Errorf("header：%q", h)
	}
	if h := BuildHint("checking for EVP_MAC... no"); h != "" {
		t.Errorf("不是錯誤行不應提示：%q", h)
	}
}

func TestCleanBuildRequires(t *testing.T) {
	got, err := CleanBuildRequires([]string{"pam-devel", "pkgconfig(openssl)", "/usr/bin/login", "perl(Foo::Bar)", "pam-devel", ""})
	if err != nil || len(got) != 4 {
		t.Fatalf("got %v err %v", got, err)
	}
	for _, bad := range []string{"foo >= 1", "-y", "a;b", "$(x)", "a b"} {
		if _, err := CleanBuildRequires([]string{bad}); err == nil {
			t.Errorf("%q 應拒絕", bad)
		}
	}
}
