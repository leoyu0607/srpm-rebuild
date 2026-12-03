package job

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/config"
	"github.com/leoyu0607/srpm-rebuild/internal/engine"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/store"
)

// Reporter 接收 base image 建置的進度。
type Reporter interface {
	EnvStage(key, status, text string)
	EnvProgress(key string, cur, total int64, unit, text string, rate float64)
	Log(line string)
}

// Bases 管理 base image：用到才建、建過保存、同一 image 只建一次、LRU 清理。
type Bases struct {
	cfg config.Config
	st  *store.Store
	hc  *http.Client

	mu       sync.Mutex
	locks    map[string]chan struct{}
	inUse    map[string]int
	probes   map[string]probeEntry
	building map[string]*BuildStatus
}

type probeEntry struct {
	vault bool
	at    time.Time
}

// BuildStatus 是「映像管理」頁上顯示的背景建置狀態。
type BuildStatus struct {
	Slug    string  `json:"slug"`
	Label   string  `json:"label"`
	Stage   string  `json:"stage"`
	Text    string  `json:"text"`
	Percent float64 `json:"percent"`
	Error   string  `json:"error,omitempty"`
	Done    bool    `json:"done"`
}

// NewBases 建立 base image 管理器。
func NewBases(cfg config.Config, st *store.Store) *Bases {
	return &Bases{
		cfg:      cfg,
		st:       st,
		hc:       &http.Client{Timeout: 20 * time.Second},
		locks:    map[string]chan struct{}{},
		inUse:    map[string]int{},
		probes:   map[string]probeEntry{},
		building: map[string]*BuildStatus{},
	}
}

func (b *Bases) epelURL(t osmap.Target) string {
	switch t.Major {
	case 7:
		return b.cfg.EPEL7URL
	case 8:
		return b.cfg.EPEL8URL
	case 9:
		return b.cfg.EPEL9URL
	}
	return strings.Replace(b.cfg.EPEL9URL, "/9/", "/"+strconv.Itoa(t.Major)+"/", 1)
}

// Recipe 判斷 vault／正式 repo（結果快取 1 小時）並產生配方。
func (b *Bases) Recipe(ctx context.Context, t osmap.Target, arch string) (osmap.Recipe, error) {
	key := t.BuildDistro + "-" + t.Minor + "-" + arch
	b.mu.Lock()
	p, ok := b.probes[key]
	b.mu.Unlock()
	if !ok || time.Since(p.at) > time.Hour {
		vault, err := osmap.ProbeVault(ctx, b.hc, t, arch)
		if err != nil {
			// 網路暫時不通時，沿用既有的 image 紀錄
			if meta, found := b.latestMeta(key); found {
				vault = meta.Vault
			} else {
				return osmap.Recipe{}, err
			}
		}
		p = probeEntry{vault: vault, at: time.Now()}
		b.mu.Lock()
		b.probes[key] = p
		b.mu.Unlock()
	}
	return osmap.NewRecipe(t, arch, p.vault, b.epelURL(t)), nil
}

func (b *Bases) latestMeta(slug string) (store.ImageMeta, bool) {
	var best store.ImageMeta
	found := false
	for _, m := range b.st.Images() {
		if m.Slug == slug && (!found || m.Created.After(best.Created)) {
			best, found = m, true
		}
	}
	return best, found
}

func (b *Bases) lockChan(tag string) chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch, ok := b.locks[tag]
	if !ok {
		ch = make(chan struct{}, 1)
		b.locks[tag] = ch
	}
	return ch
}

// Acquire / Release 標記 image 使用中（不會被 LRU 清掉）。
func (b *Bases) Acquire(tag string) {
	b.mu.Lock()
	b.inUse[tag]++
	b.mu.Unlock()
}

// Release 解除使用中標記。
func (b *Bases) Release(tag string) {
	b.mu.Lock()
	if b.inUse[tag]--; b.inUse[tag] <= 0 {
		delete(b.inUse, tag)
	}
	b.mu.Unlock()
}

func (b *Bases) isInUse(tag string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inUse[tag] > 0 {
		return true
	}
	if ch, ok := b.locks[tag]; ok && len(ch) > 0 {
		return true // 正在建置
	}
	return false
}

func (b *Bases) ready(ctx context.Context, eng *engine.Client, r osmap.Recipe) bool {
	if _, err := eng.ImageInspect(ctx, r.BaseImage()); err != nil {
		return false
	}
	_, err := eng.ImageInspect(ctx, r.TargetImage())
	return err == nil
}

func (b *Bases) stale(r osmap.Recipe) bool {
	if r.Vault || b.cfg.LatestRebuildDays <= 0 {
		return false
	}
	m, ok := b.st.Images()[r.Tag()]
	return ok && time.Since(m.Created) > time.Duration(b.cfg.LatestRebuildDays)*24*time.Hour
}

// ProxyEnv 傳回要帶入容器的 proxy 環境變數。
func ProxyEnv() []string {
	var out []string
	for _, k := range []string{"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if v := os.Getenv(k); v != "" {
			out = append(out, k+"="+v)
		}
	}
	return append(out, "LC_ALL=C")
}

// Ensure 確保 base 與 target image 存在；不存在（或 force、或最新版過期）時建立。
func (b *Bases) Ensure(ctx context.Context, eng *engine.Client, t osmap.Target, arch string, force bool, rep Reporter) (osmap.Recipe, error) {
	r, err := b.Recipe(ctx, t, arch)
	if err != nil {
		return r, err
	}
	lk := b.lockChan(r.Tag())
	waited := false
	select {
	case lk <- struct{}{}:
	default:
		waited = true
		rep.Log("其他工作正在準備相同的環境，等待完成…")
		rep.EnvStage("pull", StageRunning, "等待其他工作準備相同環境…")
		select {
		case lk <- struct{}{}:
		case <-ctx.Done():
			return r, ctx.Err()
		}
	}
	defer func() { <-lk }()

	if !force && b.ready(ctx, eng, r) {
		if !b.stale(r) {
			if waited {
				for _, s := range envStages {
					rep.EnvStage(s.Key, StageDone, "由其他工作建立")
				}
			}
			if _, ok := b.st.Images()[r.Tag()]; !ok {
				b.st.PutImage(store.ImageMeta{Tag: r.Tag(), Slug: r.Slug(), Label: labelFor(r), Vault: r.Vault, Created: time.Now(), LastUsed: time.Now()})
			}
			b.st.TouchImage(r.Tag())
			rep.Log(fmt.Sprintf("使用既有的環境 %s（不需重建）", r.BaseImage()))
			return r, nil
		}
		rep.Log(fmt.Sprintf("環境 %s 已超過 %d 天（最新小版本），自動重建", r.BaseImage(), b.cfg.LatestRebuildDays))
	}
	rep.Log(fmt.Sprintf("首次使用 %s（%s），建立環境 %s", r.Target.Label, r.Arch, r.BaseImage()))
	if err := b.build(ctx, eng, r, rep); err != nil {
		return r, err
	}
	return r, nil
}

func labelFor(r osmap.Recipe) string {
	l := osmap.Distros[0].Label
	for _, d := range osmap.Distros {
		if d.Key == r.Target.BuildDistro {
			l = d.Label
		}
	}
	s := l + " " + r.Target.Minor + " " + r.Arch
	if !r.Vault {
		s += "（最新版）"
	}
	return s
}

func (b *Bases) build(ctx context.Context, eng *engine.Client, r osmap.Recipe, rep Reporter) (err error) {
	cur := ""
	defer func() {
		if err != nil && cur != "" {
			rep.EnvStage(cur, StageFailed, err.Error())
		}
	}()
	var oldIDs []string
	for _, ref := range []string{r.BaseImage(), r.TargetImage()} {
		if d, e := eng.ImageInspect(ctx, ref); e == nil {
			oldIDs = append(oldIDs, d.ID)
		}
	}
	platform := osmap.Platform(r.Arch)
	env := ProxyEnv()
	labels := map[string]string{"srpm-rebuild": "base-build"}

	// 1. 拉取 image
	cur = "pull"
	rep.EnvStage("pull", StageRunning, r.Image)
	img := r.Image
	if err = b.pull(ctx, eng, img, platform, rep); err != nil {
		if r.FallbackImage == "" || ctx.Err() != nil {
			return fmt.Errorf("拉取 %s 失敗：%w", img, err)
		}
		rep.Log(fmt.Sprintf("找不到 %s（%v），改用 %s 並同步到 %s 的套件", img, err, r.FallbackImage, r.Target.Minor))
		img = r.FallbackImage
		rep.EnvStage("pull", StageRunning, img)
		if err = b.pull(ctx, eng, img, platform, rep); err != nil {
			return fmt.Errorf("拉取 %s 失敗：%w", img, err)
		}
	}
	rep.EnvStage("pull", StageDone, img)

	// 2. 設定 repo → commit 為 target image
	cur = "repo"
	rep.EnvStage("repo", StageRunning, "")
	if err = b.runAndCommit(ctx, eng, engine.RunSpec{
		Image: img, Cmd: []string{"/bin/bash", "-c", r.SetupScript}, Env: env, Platform: platform, Labels: labels, Keep: true,
	}, "repo", osmap.TargetRepo, r.Tag(), rep); err != nil {
		return err
	}
	rep.EnvStage("repo", StageDone, "")

	// 3. 安裝編譯工具 → 4. commit 為 base image
	cur = "tools"
	rep.EnvStage("tools", StageRunning, "")
	tid, err := eng.ImageInspect(ctx, r.TargetImage())
	if err != nil {
		return fmt.Errorf("找不到剛建立的 %s：%w", r.TargetImage(), err)
	}
	if err = b.runAndCommit(ctx, eng, engine.RunSpec{
		Image: tid.ID, Cmd: []string{"/bin/bash", "-c", r.ToolsScript}, Env: env, Platform: platform, Labels: labels, Keep: true,
	}, "tools", osmap.BaseRepo, r.Tag(), rep); err != nil {
		return err
	}
	cur = ""

	now := time.Now()
	b.st.PutImage(store.ImageMeta{Tag: r.Tag(), Slug: r.Slug(), Label: labelFor(r), Vault: r.Vault, Created: now, LastUsed: now})
	rep.Log("環境建立完成：" + r.BaseImage())

	// 清掉被取代的舊 image：同 tag 重建前的 ID，以及同版本不同配方 hash 的舊 tag
	for _, id := range oldIDs {
		_ = eng.ImageRemove(context.Background(), id)
	}
	for tag, m := range b.st.Images() {
		if m.Slug == r.Slug() && tag != r.Tag() && !b.isInUse(tag) {
			if b.removeTag(context.Background(), eng, tag) == nil {
				rep.Log("已刪除舊配方的環境：" + tag)
			}
		}
	}
	go b.Cleanup(context.Background(), eng)
	return nil
}

// runAndCommit 執行腳本，成功後 commit。stage 為 tools 時會另外回報 commit 階段。
func (b *Bases) runAndCommit(ctx context.Context, eng *engine.Client, spec engine.RunSpec, stage, repo, tag string, rep Reporter) error {
	code, cid, err := eng.Run(ctx, spec, func(line string) { b.envLine(stage, line, rep) })
	if cid != "" {
		defer eng.ContainerRemove(context.Background(), cid)
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("腳本結束碼 %d（詳見 log）", code)
	}
	if stage == "tools" {
		rep.EnvStage("tools", StageDone, "")
		rep.EnvStage("commit", StageRunning, "")
	}
	if _, err := eng.Commit(ctx, cid, repo, tag); err != nil {
		if stage == "tools" {
			rep.EnvStage("commit", StageFailed, err.Error())
		}
		return fmt.Errorf("儲存 image 失敗：%w", err)
	}
	if stage == "tools" {
		rep.EnvStage("commit", StageDone, "")
	}
	return nil
}

func (b *Bases) envLine(stage, line string, rep Reporter) {
	if strings.HasPrefix(line, Marker) {
		return
	}
	rep.Log(line)
	if p, ok := ParsePkgLine(line); ok {
		switch p.Phase {
		case "install":
			rep.EnvProgress(stage, int64(p.Current), int64(p.Total), "pkgs", "installing "+p.Package, 0)
		case "download":
			rep.EnvProgress(stage, int64(p.Current), int64(p.Total), "pkgs", "下載 "+p.Package, 0)
		}
	}
}

func (b *Bases) pull(ctx context.Context, eng *engine.Client, ref, platform string, rep Reporter) error {
	rep.Log("拉取 " + ref + "（" + platform + "）")
	var lastT time.Time
	var lastB int64
	var rate float64
	return eng.Pull(ctx, ref, platform, func(p engine.PullProgress) {
		now := time.Now()
		if !lastT.IsZero() {
			if dt := now.Sub(lastT).Seconds(); dt >= 0.5 {
				inst := float64(p.Current-lastB) / dt
				if rate == 0 {
					rate = inst
				} else {
					rate = rate*0.6 + inst*0.4
				}
				lastT, lastB = now, p.Current
			}
		} else {
			lastT, lastB = now, p.Current
		}
		text := fmt.Sprintf("%d / %d 層", p.Done, p.Layers)
		rep.EnvProgress("pull", p.Current, p.Total, "bytes", text, rate)
	})
}

// ImageInfo 是一個 base 環境（base + target image）。
type ImageInfo struct {
	Tag      string    `json:"tag"`
	Slug     string    `json:"slug"`
	Label    string    `json:"label"`
	Vault    bool      `json:"vault"`
	Size     int64     `json:"size"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
	InUse    bool      `json:"in_use"`
}

// VolumeInfo 是 dnf 快取 volume。
type VolumeInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// ImagesView 是映像管理頁的資料。
type ImagesView struct {
	Images   []ImageInfo   `json:"images"`
	Volumes  []VolumeInfo  `json:"volumes"`
	Used     int64         `json:"used"`
	Limit    int64         `json:"limit"`
	Building []BuildStatus `json:"building"`
}

func normRepoTag(rt string) (repo, tag string) {
	rt = strings.TrimPrefix(rt, "localhost/")
	rt = strings.TrimPrefix(rt, "docker.io/")
	return engine.SplitRef(rt)
}

// List 列出所有 base 環境與 dnf 快取 volume。
func (b *Bases) List(ctx context.Context, eng *engine.Client) (ImagesView, error) {
	v := ImagesView{Limit: int64(b.cfg.ImageSpaceLimitGB) << 30}
	b.mu.Lock()
	for _, s := range b.building {
		v.Building = append(v.Building, *s)
	}
	b.mu.Unlock()
	sort.Slice(v.Building, func(i, j int) bool { return v.Building[i].Slug < v.Building[j].Slug })
	if eng == nil {
		return v, errors.New("容器引擎尚未就緒")
	}
	list, err := eng.ImageList(ctx)
	if err != nil {
		return v, err
	}
	meta := b.st.Images()
	byTag := map[string]*ImageInfo{}
	for _, im := range list {
		for _, rt := range im.RepoTags {
			repo, tag := normRepoTag(rt)
			if repo != osmap.BaseRepo && repo != osmap.TargetRepo {
				continue
			}
			info, ok := byTag[tag]
			if !ok {
				slug, _ := osmap.SplitTag(tag)
				info = &ImageInfo{Tag: tag, Slug: slug, Label: slug, Created: time.Unix(im.Created, 0)}
				byTag[tag] = info
			}
			// base 的大小已包含 target 的各層
			if repo == osmap.BaseRepo || info.Size == 0 {
				info.Size = im.Size
			}
		}
	}
	for tag, info := range byTag {
		if m, ok := meta[tag]; ok {
			info.Label, info.Vault, info.LastUsed = m.Label, m.Vault, m.LastUsed
			if !m.Created.IsZero() {
				info.Created = m.Created
			}
		}
		if info.LastUsed.IsZero() {
			info.LastUsed = info.Created
		}
		info.InUse = b.isInUse(tag)
		v.Images = append(v.Images, *info)
		v.Used += info.Size
	}
	sort.Slice(v.Images, func(i, j int) bool { return v.Images[i].LastUsed.After(v.Images[j].LastUsed) })
	for name, size := range eng.VolumeSizes(ctx) {
		if strings.HasPrefix(name, CacheVolumePrefix) {
			v.Volumes = append(v.Volumes, VolumeInfo{Name: name, Size: size})
			v.Used += size
		}
	}
	sort.Slice(v.Volumes, func(i, j int) bool { return v.Volumes[i].Name < v.Volumes[j].Name })
	return v, nil
}

// CacheVolumePrefix 是 dnf 快取 volume 的名稱前綴。
const CacheVolumePrefix = "srpm-rebuild-dnfcache-"

func (b *Bases) removeTag(ctx context.Context, eng *engine.Client, tag string) error {
	var errs []string
	for _, ref := range []string{osmap.BaseRepo + ":" + tag, osmap.TargetRepo + ":" + tag} {
		if err := eng.ImageRemove(ctx, ref); err != nil && !errors.Is(err, engine.ErrNotFound) {
			errs = append(errs, err.Error())
		}
	}
	b.st.DeleteImage(tag)
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "；"))
	}
	return nil
}

// Delete 刪除一個 base 環境（或 vol: 開頭的快取 volume）。使用中的不能刪。
func (b *Bases) Delete(ctx context.Context, eng *engine.Client, key string) error {
	if eng == nil {
		return errors.New("容器引擎尚未就緒")
	}
	if name, ok := strings.CutPrefix(key, "vol:"); ok {
		if !strings.HasPrefix(name, CacheVolumePrefix) {
			return errors.New("只能刪除 srpm-rebuild 建立的 volume")
		}
		return eng.VolumeRemove(ctx, name)
	}
	if b.isInUse(key) {
		return errors.New("此環境正在使用中，無法刪除")
	}
	return b.removeTag(ctx, eng, key)
}

// Cleanup 超過空間上限時，依最後使用時間刪除最久沒用的環境；使用中的不會被刪。
func (b *Bases) Cleanup(ctx context.Context, eng *engine.Client) []string {
	if eng == nil || b.cfg.ImageSpaceLimitGB <= 0 {
		return nil
	}
	v, err := b.List(ctx, eng)
	if err != nil {
		return nil
	}
	var items []store.LRUItem
	slugUsed := map[string]time.Time{}
	for _, im := range v.Images {
		items = append(items, store.LRUItem{Key: im.Tag, Size: im.Size, LastUsed: im.LastUsed, InUse: im.InUse})
		if im.LastUsed.After(slugUsed[im.Slug]) {
			slugUsed[im.Slug] = im.LastUsed
		}
	}
	for _, vol := range v.Volumes {
		slug := strings.TrimPrefix(vol.Name, CacheVolumePrefix)
		inUse := false
		for _, im := range v.Images {
			if im.Slug == slug && im.InUse {
				inUse = true
			}
		}
		items = append(items, store.LRUItem{Key: "vol:" + vol.Name, Size: vol.Size, LastUsed: slugUsed[slug], InUse: inUse})
	}
	var removed []string
	for _, k := range store.SelectEvictions(items, v.Limit) {
		if err := b.Delete(ctx, eng, k); err == nil {
			removed = append(removed, k)
		}
	}
	return removed
}

// statusReporter 把背景建置的進度記錄到 BuildStatus。
type statusReporter struct {
	b  *Bases
	st *BuildStatus
}

func (s statusReporter) EnvStage(key, status, text string) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, e := range envStages {
		if e.Key == key {
			s.st.Stage = e.Label
		}
	}
	s.st.Text = text
	if status == StageRunning {
		s.st.Percent = 0
	}
}

func (s statusReporter) EnvProgress(key string, cur, total int64, unit, text string, rate float64) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if total > 0 {
		s.st.Percent = float64(cur) * 100 / float64(total)
	}
	s.st.Text = text
}

func (s statusReporter) Log(string) {}

// Prepare 在背景建立（或強制重建）環境，進度顯示在映像管理頁。
func (b *Bases) Prepare(eng *engine.Client, t osmap.Target, arch string, force bool) error {
	if eng == nil {
		return errors.New("容器引擎尚未就緒")
	}
	slug := t.BuildDistro + "-" + t.Minor + "-" + arch
	b.mu.Lock()
	if s, ok := b.building[slug]; ok && !s.Done {
		b.mu.Unlock()
		return errors.New("此環境正在建立中")
	}
	st := &BuildStatus{Slug: slug, Label: t.Label + " " + arch, Stage: "準備中"}
	b.building[slug] = st
	b.mu.Unlock()
	go func() {
		_, err := b.Ensure(context.Background(), eng, t, arch, force, statusReporter{b, st})
		b.mu.Lock()
		st.Done = true
		st.Percent = 100
		if err != nil {
			st.Error = err.Error()
		} else {
			st.Stage, st.Text = "完成", ""
		}
		b.mu.Unlock()
		time.AfterFunc(2*time.Minute, func() {
			b.mu.Lock()
			if b.building[slug] == st {
				delete(b.building, slug)
			}
			b.mu.Unlock()
		})
	}()
	return nil
}
