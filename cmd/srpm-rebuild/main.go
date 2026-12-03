// srpm-rebuild：上傳 SRPM、選擇客戶的 OS 版本，在相同版本的乾淨容器內重編。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/config"
	"github.com/leoyu0607/srpm-rebuild/internal/doctor"
	"github.com/leoyu0607/srpm-rebuild/internal/engine"
	"github.com/leoyu0607/srpm-rebuild/internal/job"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/server"
	"github.com/leoyu0607/srpm-rebuild/internal/specedit"
	"github.com/leoyu0607/srpm-rebuild/internal/store"
	"github.com/leoyu0607/srpm-rebuild/web"
)

// version 由 -ldflags "-X main.version=..." 設定。
var version = "dev"

const usage = `srpm-rebuild %s — 在目標 OS 版本的乾淨容器內重編 SRPM

用法：
  srpm-rebuild serve  [--listen 127.0.0.1:8080]     啟動 Web 介面
  srpm-rebuild doctor [--fix]                        環境檢測（--fix：確認後以 sudo 執行修正指令）
  srpm-rebuild build  --os rocky-8.6 [選項] x.src.rpm  以 CLI 重編
  srpm-rebuild os                                    列出可選的目標版本
  srpm-rebuild version

資料目錄：%s（可用環境變數 SRPM_REBUILD_HOME 變更）
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, version, config.DataDir())
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "build":
		err = cmdBuild(os.Args[2:])
	case "os":
		err = cmdOS()
	case "version", "--version", "-v":
		fmt.Println("srpm-rebuild", version)
	case "help", "-h", "--help":
		fmt.Printf(usage, version, config.DataDir())
	default:
		fmt.Fprintf(os.Stderr, "未知的子指令：%s\n\n", os.Args[1])
		fmt.Fprintf(os.Stderr, usage, version, config.DataDir())
		os.Exit(2)
	}
	if err != nil {
		var ec exitCode
		if errors.As(err, &ec) {
			os.Exit(int(ec))
		}
		fmt.Fprintln(os.Stderr, "✘", err)
		os.Exit(1)
	}
}

type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func loadAll() (config.Config, *store.Store, *osmap.Catalog, error) {
	dir := config.DataDir()
	cfg, err := config.Load(dir)
	if err != nil {
		return cfg, nil, nil, err
	}
	st, err := store.Open(dir)
	if err != nil {
		return cfg, nil, nil, err
	}
	cat, err := osmap.NewCatalog(cfg.ExtraVersions)
	if err != nil {
		fmt.Fprintln(os.Stderr, "⚠", err)
	}
	return cfg, st, cat, nil
}

func doctorOpts(cfg config.Config) doctor.Options {
	return doctor.Options{Engine: cfg.Engine, Socket: cfg.Socket, TestImage: cfg.TestImage, DataDir: config.DataDir(), DiskWarnGB: cfg.DiskWarnGB}
}

// printDoctor 在終端印出檢查清單（✔ / ⚠ / ✘ + 修正指令）。
func printDoctor(w io.Writer, r *doctor.Result) {
	icon := map[string]string{doctor.OK: "✔", doctor.Warn: "⚠", doctor.Fail: "✘", doctor.Skip: "–"}
	fmt.Fprintln(w, "環境檢查：")
	for _, c := range r.Checks {
		fmt.Fprintf(w, "  %s %d. %s：%s\n", icon[c.Status], c.ID, c.Title, c.Detail)
		for _, n := range c.Notes {
			fmt.Fprintf(w, "       · %s\n", n)
		}
		if c.Status == doctor.Fail || c.Status == doctor.Warn || strings.HasPrefix(strings.Join(c.Fix, ""), "# 選配") {
			for _, f := range c.Fix {
				fmt.Fprintf(w, "       $ %s\n", strings.TrimPrefix(f, "$ "))
			}
		}
	}
	if r.Ready {
		fmt.Fprintf(w, "→ 環境就緒：使用 %s（%s）\n", r.Engine, r.Socket)
	} else {
		fmt.Fprintln(w, "→ 環境檢查未通過，編譯功能暫時停用。依上方指示修正後重新檢查（Web 介面可按「重新檢查」，不用重啟）。")
	}
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	fix := fs.Bool("fix", false, "列出修正指令，確認後以 sudo 執行")
	fs.Parse(args)
	cfg, _, _, err := loadAll()
	if err != nil {
		return err
	}
	sys := doctor.NewRealSystem()
	defer sys.Close()
	ctx := context.Background()
	r := doctor.Run(ctx, sys, doctorOpts(cfg))
	printDoctor(os.Stdout, r)
	if !*fix {
		if !r.Ready {
			return exitCode(1)
		}
		return nil
	}
	fixes := r.Fixes()
	if len(fixes) == 0 {
		fmt.Println("\n沒有可自動執行的修正指令。")
		return nil
	}
	fmt.Println("\n將執行以下指令：")
	for _, f := range fixes {
		fmt.Println("  $", f)
	}
	fmt.Print("確定要執行嗎？[y/N] ")
	ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Println("已取消。")
		return nil
	}
	for _, f := range fixes {
		fmt.Println("\n$", f)
		cmd := exec.Command("sh", "-c", f)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Println("✘ 執行失敗：", err)
		}
	}
	fmt.Println("\n重新檢查：")
	r = doctor.Run(ctx, sys, doctorOpts(cfg))
	printDoctor(os.Stdout, r)
	fmt.Println("（若剛加入 docker 群組或修改 subuid，可能需要重新登入才會生效）")
	return nil
}

func cmdOS() error {
	_, st, cat, err := loadAll()
	if err != nil {
		return err
	}
	have := map[string][]string{}
	for _, m := range st.Images() {
		have[m.Slug[:strings.LastIndex(m.Slug, "-")]] = append(have[m.Slug[:strings.LastIndex(m.Slug, "-")]], m.Slug[strings.LastIndex(m.Slug, "-")+1:])
	}
	for _, t := range cat.List() {
		mark := ""
		if a := have[t.BuildDistro+"-"+t.Minor]; len(a) > 0 {
			sort.Strings(a)
			mark = "（已有環境：" + strings.Join(a, ", ") + "）"
		}
		fmt.Printf("  %-14s %s%s\n", t.Key, t.Label, mark)
	}
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "", "綁定位址（預設讀取 config.yaml，127.0.0.1:8080）")
	fs.Parse(args)
	cfg, st, cat, err := loadAll()
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	unlock, err := st.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	sys := doctor.NewRealSystem()
	defer sys.Close()

	m := job.NewManager(cfg, st, cat)
	srv := server.New(m, sys, doctorOpts(cfg), web.FS, cfg.MaxUploadMB)
	fmt.Println("srpm-rebuild", version, "· 資料目錄", config.DataDir())
	r := srv.Recheck(context.Background())
	printDoctor(os.Stdout, r)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server.StartImageJanitor(ctx, m)
	hs := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	fmt.Printf("\n服務已啟動：http://%s\n", cfg.Listen)
	if !strings.HasPrefix(cfg.Listen, "127.0.0.1") && !strings.HasPrefix(cfg.Listen, "localhost") {
		fmt.Println("⚠ 服務綁定在非本機位址，且沒有登入機制，請確認網路環境安全。")
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	fmt.Println("\n正在停止服務…")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// parseInterspersed 允許旗標與位置參數交錯（例如 build x.src.rpm --os rocky-8.6）。
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return pos
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	osKey := fs.String("os", "", "目標版本，例如 rocky-8.6、rhel-8.6、centos-7.9（srpm-rebuild os 可列出全部）")
	arch := fs.String("arch", "x86_64", "架構：x86_64 / aarch64")
	epel := fs.Bool("epel", false, "啟用 EPEL")
	nocheck := fs.Bool("nocheck", false, "略過 %check")
	suffix := fs.String("release-suffix", "", "Release 後綴，例如 .ai3")
	var defines, with, without, extras multiFlag
	fs.Var(&defines, "define", "rpm 巨集「名稱 值」（可重複）")
	fs.Var(&with, "with", "--with 條件（可重複）")
	fs.Var(&without, "without", "--without 條件（可重複）")
	fs.Var(&extras, "extra", "額外相依 RPM 檔（可重複）")
	var addBR multiFlag
	fs.Var(&addBR, "add-br", "額外 BuildRequires：spec 沒宣告但編譯需要的套件，從目標 repo 安裝（可重複或逗號分隔，例如 pam-devel）")
	relax := fs.String("relax", "", "放寬版本限制的相依名稱，逗號分隔")
	remove := fs.String("remove", "", "移除的相依名稱，逗號分隔")
	autoRelax := fs.Bool("auto-relax", false, "套用所有建議：放寬「版本不足」的相依、/bin 等舊路徑改用 /usr 路徑")
	force := fs.Bool("force", false, "分析有問題時仍照原 spec 編譯")
	analyzeOnly := fs.Bool("analyze-only", false, "只做分析，不編譯")
	out := fs.String("out", "", "把產出檔複製到此目錄")
	quiet := fs.Bool("q", false, "不顯示 log，只顯示階段")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "用法：srpm-rebuild build --os <版本> [選項] x.src.rpm")
		fs.PrintDefaults()
	}
	pos := parseInterspersed(fs, args)
	if len(pos) != 1 || *osKey == "" {
		fs.Usage()
		return exitCode(2)
	}

	cfg, st, cat, err := loadAll()
	if err != nil {
		return err
	}
	unlock, err := st.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	sys := doctor.NewRealSystem()
	defer sys.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	r := doctor.Run(ctx, sys, doctorOpts(cfg))
	if !r.Ready {
		printDoctor(os.Stderr, r)
		return errors.New("環境檢查未通過")
	}
	fmt.Printf("✔ 環境就緒：%s（%s）\n", r.Engine, r.Socket)
	m := job.NewManager(cfg, st, cat)
	eng := engine.New(r.Socket)
	eng.Kind = r.Engine
	m.SetEngine(eng)

	f, err := os.Open(pos[0])
	if err != nil {
		return err
	}
	var ups []job.Upload
	for _, e := range extras {
		ef, err := os.Open(e)
		if err != nil {
			return err
		}
		defer ef.Close()
		ups = append(ups, job.Upload{Name: filepath.Base(e), R: ef})
	}
	j, err := m.Create(job.Upload{Name: filepath.Base(pos[0]), R: f}, ups, job.Options{
		OS: *osKey, Arch: *arch, EPEL: *epel, NoCheck: *nocheck, ReleaseSuffix: *suffix,
		Defines: defines, With: with, Without: without,
		ExtraBuildRequires: splitComma(strings.Join(addBR, ",")),
	})
	f.Close()
	if err != nil {
		return err
	}
	fmt.Printf("job %s：%s-%s-%s → %s（%s）\n", j.ID, j.SRPM.Name, j.SRPM.Version, j.SRPM.Release, j.Target.Label, j.Options.Arch)

	printer := newPrinter(*quiet)
	go func() {
		<-ctx.Done()
		m.Cancel(j.ID)
	}()
	j = m.WaitDone(context.Background(), j.ID, printer.event)
	printer.flush()
	if j.State == job.StateFailed {
		return errors.New(j.Error)
	}

	// 分析結果
	a := j.Analysis
	fmt.Printf("\n相依分析（%d 項，%d 項有問題）：\n", len(a.Items), a.Issues)
	if a.Note != "" {
		fmt.Println("  ⚠", a.Note)
	}
	icon := map[string]string{job.DepOK: "✅", job.DepVersion: "⚠️ ", job.DepMissing: "❌", job.DepRich: "◇ ", job.DepUsrMove: "⚠️ "}
	for _, it := range a.Items {
		avail := it.Available
		if avail == "" {
			avail = "—"
		}
		note := ""
		if it.Added {
			note = "（額外加入）"
		}
		if it.Status == job.DepUsrMove {
			note += "（目標已併入 /usr，建議改用 /usr 路徑）"
		}
		fmt.Printf("  %s %-45s 目標：%s%s\n", icon[it.Status], it.Req, avail, note)
	}
	if *analyzeOnly {
		return nil
	}
	decisions := map[string]specedit.Action{}
	for _, n := range splitComma(*relax) {
		decisions[n] = specedit.Relax
	}
	for _, n := range splitComma(*remove) {
		decisions[n] = specedit.Remove
	}
	if *autoRelax {
		for _, it := range a.Items {
			if it.Suggest != "" && !it.Added {
				if _, set := decisions[it.Name]; !set {
					decisions[it.Name] = it.Suggest
				}
			}
		}
	}
	unhandled := 0
	for _, it := range a.Items {
		if (it.Status == job.DepVersion || it.Status == job.DepMissing || it.Status == job.DepUsrMove) && decisions[it.Name] == "" {
			unhandled++
		}
	}
	if unhandled > 0 && !*force {
		fmt.Printf("\n有 %d 項相依未處理。可加上：\n"+
			"  --auto-relax              套用所有建議（放寬版本不足、舊路徑改用 /usr）\n"+
			"  --relax a,b / --remove c  個別指定\n"+
			"  --add-br pam-devel        補上 spec 沒宣告的 BuildRequires\n"+
			"  --epel / --extra x.rpm    提供缺少的套件\n"+
			"  --force                   照原 spec 編譯\n", unhandled)
		return exitCode(2)
	}
	if err := m.Confirm(j.ID, job.ConfirmRequest{Decisions: decisions}); err != nil {
		return err
	}
	j = m.WaitDone(context.Background(), j.ID, printer.event)
	printer.flush()
	if j.State == job.StateFailed {
		return errors.New(j.Error)
	}

	fmt.Println()
	for _, c := range j.SpecChanges {
		fmt.Println("  spec：", c)
	}
	outDir := filepath.Join(st.JobDir(j.ID), "out")
	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
		for _, a := range j.Artifacts {
			src, _ := m.ArtifactPath(j.ID, a.Name)
			if err := copyFile(src, filepath.Join(*out, a.Name)); err != nil {
				return err
			}
		}
		outDir = *out
	}
	fmt.Println("產出檔案（" + outDir + "）：")
	for _, a := range j.Artifacts {
		fmt.Printf("  %-8s %s\n", a.Kind, a.Name)
	}
	switch {
	case j.Verify == nil || j.Verify.Skipped:
		fmt.Println("⚠ 沒有可試裝的二進位 RPM")
	case j.Verify.OK:
		fmt.Println("✔ 安裝驗證通過")
	default:
		fmt.Println("✘ 安裝驗證失敗，以下相依解不開：")
		for _, p := range j.Verify.Problems {
			fmt.Println("   ", p)
		}
		return exitCode(3)
	}
	return nil
}

func splitComma(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	o, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(o, in); err != nil {
		o.Close()
		return err
	}
	return o.Close()
}

// printer 把 job 事件印到終端：階段變化一定印，log 依 -q 決定。
type printer struct {
	quiet   bool
	status  map[string]string
	lastPct map[string]int64
}

func newPrinter(quiet bool) *printer {
	return &printer{quiet: quiet, status: map[string]string{}, lastPct: map[string]int64{}}
}

func (p *printer) event(e job.Event) {
	switch e.Type {
	case "log":
		if !p.quiet {
			fmt.Println("  │", e.Data.(string))
		}
	case "stage", "done":
		j := e.Data.(*job.Job)
		for _, s := range j.Stages {
			if p.status[s.Key] == s.Status {
				continue
			}
			p.status[s.Key] = s.Status
			switch s.Status {
			case job.StageRunning:
				fmt.Printf("▶ %s\n", s.Label)
			case job.StageDone:
				fmt.Printf("✔ %s %s\n", s.Label, s.Text)
			case job.StageFailed:
				fmt.Printf("✘ %s %s\n", s.Label, s.Text)
			}
		}
	case "progress":
		if !p.quiet {
			return // log 已經包含進度
		}
		s := e.Data.(*job.Stage)
		if s.Total > 0 {
			pct := s.Current * 100 / s.Total
			if pct/10 != p.lastPct[s.Key]/10 {
				p.lastPct[s.Key] = pct
				fmt.Printf("   %s %d%%（%s）\n", s.Label, pct, s.Text)
			}
		}
	}
}

func (p *printer) flush() {}
