package job

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/config"
	"github.com/leoyu0607/srpm-rebuild/internal/engine"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/rpm"
	"github.com/leoyu0607/srpm-rebuild/internal/specedit"
	"github.com/leoyu0607/srpm-rebuild/internal/store"
)

// Event 是推送給 SSE / CLI 的事件。
type Event struct {
	Type string // stage / progress / log / done / error
	Data any
}

// Manager 管理所有 job。
type Manager struct {
	cfg   config.Config
	st    *store.Store
	cat   *osmap.Catalog
	Bases *Bases

	mu      sync.Mutex
	eng     *engine.Client
	jobs    map[string]*Job
	subs    map[string]map[chan Event]struct{}
	cancels map[string]context.CancelFunc
	logs    map[string]*os.File
	sem     chan struct{}
}

// NewManager 建立 manager，並載入既有 job；未完成的 job 標成失敗（服務中斷）。
func NewManager(cfg config.Config, st *store.Store, cat *osmap.Catalog) *Manager {
	if cfg.MaxParallel <= 0 {
		cfg.MaxParallel = 1
	}
	m := &Manager{
		cfg:     cfg,
		st:      st,
		cat:     cat,
		Bases:   NewBases(cfg, st),
		jobs:    map[string]*Job{},
		subs:    map[string]map[chan Event]struct{}{},
		cancels: map[string]context.CancelFunc{},
		logs:    map[string]*os.File{},
		sem:     make(chan struct{}, cfg.MaxParallel),
	}
	for _, id := range st.JobIDs() {
		var j Job
		if err := store.ReadJSON(filepath.Join(st.JobDir(id), "job.json"), &j); err != nil {
			continue
		}
		if Active(j.State) {
			j.State, j.Error = StateFailed, "服務中斷"
			j.StateLabel = StateLabel[j.State]
			now := time.Now()
			for _, s := range j.Stages {
				if s.Status == StageRunning {
					s.Status, s.EndedAt = StageFailed, &now
				}
			}
			_ = store.WriteJSON(filepath.Join(st.JobDir(id), "job.json"), &j)
		}
		m.jobs[id] = &j
	}
	m.prune()
	return m
}

// SetEngine 設定（或更換）容器引擎 client；nil 表示目前不可用。
func (m *Manager) SetEngine(c *engine.Client) {
	m.mu.Lock()
	m.eng = c
	m.mu.Unlock()
}

// Engine 傳回目前的容器引擎 client（可能為 nil）。
func (m *Manager) Engine() *engine.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.eng
}

// Catalog 傳回 OS 清單。
func (m *Manager) Catalog() *osmap.Catalog { return m.cat }

// Store 傳回資料目錄。
func (m *Manager) Store() *store.Store { return m.st }

func newID() string {
	b := make([]byte, 3)
	rand.Read(b)
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

var reSafeName = regexp.MustCompile(`[^A-Za-z0-9._+~^-]`)

func safeName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, `\`, "/"))
	n = reSafeName.ReplaceAllString(n, "_")
	if n == "" || n == "." || n == ".." {
		n = "file.rpm"
	}
	return n
}

// Upload 是建立 job 時的一個上傳檔。
type Upload struct {
	Name string
	R    io.Reader
}

// ValidateOptions 檢查選項並傳回目標 OS。
func (m *Manager) ValidateOptions(o *Options) (osmap.Target, error) {
	t, ok := m.cat.Lookup(o.OS)
	if !ok {
		return t, fmt.Errorf("不支援的目標版本：%q", o.OS)
	}
	if o.Arch == "" {
		o.Arch = "x86_64"
	}
	if !osmap.ValidArch(o.Arch) {
		return t, fmt.Errorf("不支援的架構：%q", o.Arch)
	}
	if !specedit.ValidSuffix(o.ReleaseSuffix) {
		return t, fmt.Errorf("Release 後綴只能包含英數字與 . _ + ~ ^")
	}
	reMacro := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	for _, d := range o.Defines {
		if d = strings.TrimSpace(d); d != "" && !reMacro.MatchString(strings.Fields(d)[0]) {
			return t, fmt.Errorf("define 格式錯誤（應為「巨集名稱 值」）：%q", d)
		}
	}
	for _, w := range append(append([]string{}, o.With...), o.Without...) {
		if w = strings.TrimSpace(w); w != "" && !reMacro.MatchString(w) {
			return t, fmt.Errorf("with/without 名稱格式錯誤：%q", w)
		}
	}
	br, err := CleanBuildRequires(o.ExtraBuildRequires)
	if err != nil {
		return t, err
	}
	o.ExtraBuildRequires = br
	return t, nil
}

var reCapability = regexp.MustCompile(`^[A-Za-z0-9_./+:-]+(\([A-Za-z0-9_./+:-]+\))?$`)

// CleanBuildRequires 檢查並整理「額外 BuildRequires」：套件名稱、pkgconfig(x) 之類的 capability 或檔案路徑。
func CleanBuildRequires(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, x := range in {
		x = strings.TrimSpace(x)
		if x == "" || seen[x] {
			continue
		}
		if !reCapability.MatchString(x) || strings.HasPrefix(x, "-") {
			return nil, fmt.Errorf("額外 BuildRequires 格式錯誤（只能填套件名稱、capability 或檔案路徑，不含版本）：%q", x)
		}
		seen[x] = true
		out = append(out, x)
	}
	return out, nil
}

// Create 驗證上傳檔、建立 job 目錄並開始分析。
func (m *Manager) Create(srpm Upload, extras []Upload, o Options) (*Job, error) {
	t, err := m.ValidateOptions(&o)
	if err != nil {
		return nil, err
	}
	if m.Engine() == nil {
		return nil, errors.New("容器引擎尚未就緒，請先完成環境檢查")
	}
	id := newID()
	dir := m.st.JobDir(id)
	for _, d := range []string{"input", "extra", "rpmbuild", "out"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o777); err != nil {
			return nil, err
		}
	}
	fail := func(err error) (*Job, error) {
		os.RemoveAll(dir)
		return nil, err
	}
	name := safeName(srpm.Name)
	if !strings.HasSuffix(name, ".src.rpm") {
		name = strings.TrimSuffix(name, ".rpm") + ".src.rpm"
	}
	srpmPath := filepath.Join(dir, "input", name)
	size, err := saveFile(srpmPath, srpm.R, int64(m.cfg.MaxUploadMB)<<20)
	if err != nil {
		return fail(err)
	}
	pkg, err := rpm.ReadPackageFile(srpmPath)
	if err != nil {
		return fail(fmt.Errorf("%s 不是合法的 RPM：%w", srpm.Name, err))
	}
	if !pkg.IsSource {
		return fail(fmt.Errorf("%s 是二進位 RPM，請上傳 SRPM（.src.rpm）", srpm.Name))
	}
	j := &Job{
		ID: id, State: StateUploaded, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		Options: o, Target: t,
		SRPM: SRPMInfo{File: name, Name: pkg.Name, Version: pkg.Version, Release: pkg.Release, Size: size, Spec: pkg.SpecFile()},
	}
	if pkg.HasEpoch {
		j.SRPM.Epoch = fmt.Sprint(pkg.Epoch)
	}
	for _, e := range extras {
		en := safeName(e.Name)
		p := filepath.Join(dir, "extra", en)
		if _, err := saveFile(p, e.R, int64(m.cfg.MaxUploadMB)<<20); err != nil {
			return fail(err)
		}
		ep, err := rpm.ReadPackageFile(p)
		if err != nil || ep.IsSource {
			return fail(fmt.Errorf("額外相依 %s 必須是二進位 RPM", e.Name))
		}
		j.Extras = append(j.Extras, ExtraRPM{File: en, NVRA: ep.NVR() + "." + ep.Arch})
	}
	j.Stages = newJobStages()
	j.StateLabel = StateLabel[j.State]

	m.mu.Lock()
	m.jobs[id] = j
	m.mu.Unlock()
	m.save(j)
	m.start(j, m.runAnalysis)
	return m.Get(id), nil
}

func saveFile(path string, r io.Reader, limit int64) (int64, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("檔案超過上傳大小上限（%d MB）", limit>>20)
	}
	return n, nil
}

// ConfirmRequest 是開始（或重新）編譯時帶入的內容。
type ConfirmRequest struct {
	Decisions map[string]specedit.Action
	// ExtraBuildRequires 不為 nil 時取代 job 原本的「額外 BuildRequires」（不需重新上傳即可補上缺少的相依）
	ExtraBuildRequires *[]string
}

// Confirm 帶入放寬／移除的決定，開始（或重新）編譯。
func (m *Manager) Confirm(id string, req ConfirmRequest) error {
	decisions := req.Decisions
	var extraBR []string
	if req.ExtraBuildRequires != nil {
		var err error
		if extraBR, err = CleanBuildRequires(*req.ExtraBuildRequires); err != nil {
			return err
		}
	}
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return errors.New("找不到 job")
	}
	if Active(j.State) {
		m.mu.Unlock()
		return errors.New("job 正在執行中")
	}
	if j.Analysis == nil {
		m.mu.Unlock()
		return errors.New("尚未完成分析，無法開始編譯")
	}
	if m.eng == nil {
		m.mu.Unlock()
		return errors.New("容器引擎尚未就緒，請先完成環境檢查")
	}
	clean := map[string]specedit.Action{}
	for k, v := range decisions {
		if v.Valid() {
			clean[k] = v
		}
	}
	j.Decisions = clean
	if req.ExtraBuildRequires != nil {
		j.Options.ExtraBuildRequires = extraBR
	}
	j.State = StateInstallingDeps
	j.Error = ""
	j.Verify = nil
	j.Artifacts = nil
	for _, s := range j.Stages {
		if s.Group == "job" && s.Key != "analyze" {
			*s = Stage{Key: s.Key, Group: s.Group, Label: s.Label, Status: StagePending}
		}
	}
	m.mu.Unlock()
	m.save(j)
	m.start(j, m.runBuild)
	return nil
}

func (m *Manager) start(j *Job, fn func(context.Context, *Job) error) {
	timeout := time.Duration(m.cfg.BuildTimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = 24 * time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	m.mu.Lock()
	m.cancels[j.ID] = cancel
	m.mu.Unlock()
	go func() {
		defer cancel()
		err := fn(ctx, j)
		m.mu.Lock()
		delete(m.cancels, j.ID)
		m.mu.Unlock()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = fmt.Errorf("超過最長執行時間（%d 分鐘）", m.cfg.BuildTimeoutMin)
			} else if errors.Is(err, context.Canceled) {
				err = errors.New("已取消")
			}
			m.fail(j, err)
		}
		m.closeLog(j.ID)
		m.prune()
	}()
}

// Cancel 取消執行中的 job。
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	c, ok := m.cancels[id]
	m.mu.Unlock()
	if !ok {
		return errors.New("job 不在執行中")
	}
	c()
	return nil
}

// Delete 刪除 job（執行中的不能刪）。
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return errors.New("找不到 job")
	}
	if Active(j.State) {
		m.mu.Unlock()
		return errors.New("job 正在執行中，請先取消")
	}
	delete(m.jobs, id)
	m.mu.Unlock()
	return m.st.RemoveJob(id)
}

// Get 傳回 job 的快照。
func (m *Manager) Get(id string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		return j.clone()
	}
	return nil
}

// Summary 是 job 清單的一筆。
type Summary struct {
	ID         string    `json:"id"`
	State      string    `json:"state"`
	StateLabel string    `json:"state_label"`
	NVR        string    `json:"nvr"`
	Target     string    `json:"target"`
	Arch       string    `json:"arch"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Error      string    `json:"error,omitempty"`
	VerifyOK   *bool     `json:"verify_ok,omitempty"`
}

// List 列出所有 job（新到舊）。
func (m *Manager) List() []Summary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Summary, 0, len(m.jobs))
	for _, j := range m.jobs {
		s := Summary{ID: j.ID, State: j.State, StateLabel: StateLabel[j.State], NVR: j.SRPM.Name + "-" + j.SRPM.Version + "-" + j.SRPM.Release,
			Target: j.Target.Label, Arch: j.Options.Arch, CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt, Error: j.Error}
		if j.Verify != nil && !j.Verify.Skipped {
			ok := j.Verify.OK
			s.VerifyOK = &ok
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID > out[k].ID })
	return out
}

// Subscribe 訂閱 job 事件；回傳的函式用來取消訂閱。
func (m *Manager) Subscribe(id string) (<-chan Event, func()) {
	ch := make(chan Event, 1024)
	m.mu.Lock()
	if m.subs[id] == nil {
		m.subs[id] = map[chan Event]struct{}{}
	}
	m.subs[id][ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subs[id], ch)
		m.mu.Unlock()
	}
}

// emit 在持有 m.mu 時呼叫。
func (m *Manager) emitLocked(id string, ev Event) {
	for ch := range m.subs[id] {
		select {
		case ch <- ev:
		default: // 訂閱者太慢時丟棄，重新連線會拿到完整狀態
		}
	}
}

func (m *Manager) save(j *Job) {
	m.mu.Lock()
	j.UpdatedAt = time.Now()
	j.StateLabel = StateLabel[j.State]
	c := j.clone()
	m.emitLocked(j.ID, Event{Type: "stage", Data: c})
	m.mu.Unlock()
	_ = store.WriteJSON(filepath.Join(m.st.JobDir(j.ID), "job.json"), c)
}

func (m *Manager) setState(j *Job, state string) {
	m.mu.Lock()
	j.State = state
	m.mu.Unlock()
	m.save(j)
}

func (m *Manager) fail(j *Job, err error) {
	m.mu.Lock()
	now := time.Now()
	j.State, j.Error = StateFailed, err.Error()
	for _, s := range j.Stages {
		if s.Status == StageRunning {
			s.Status, s.EndedAt = StageFailed, &now
		}
	}
	m.mu.Unlock()
	m.log(j, "✘ 失敗："+err.Error())
	m.save(j)
	m.mu.Lock()
	m.emitLocked(j.ID, Event{Type: "error", Data: map[string]string{"message": err.Error()}})
	m.mu.Unlock()
}

// setStage 更新階段狀態並廣播。
func (m *Manager) setStage(j *Job, key, status, text string) {
	m.mu.Lock()
	s := j.stage(key)
	if s == nil {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	switch status {
	case StageRunning:
		if s.Status != StageRunning {
			s.StartedAt, s.EndedAt = &now, nil
			s.Current, s.Total, s.Rate = 0, 0, 0
		}
	case StageDone, StageFailed, StageSkipped:
		s.EndedAt = &now
		if s.StartedAt == nil {
			s.StartedAt = &now
		}
	}
	s.Status = status
	if text != "" || status != StageRunning {
		s.Text = text
	}
	m.mu.Unlock()
	m.save(j)
}

// setProgress 更新進度（每個階段每秒最多廣播 4 次）。
func (m *Manager) setProgress(j *Job, key string, cur, total int64, unit, text string, rate float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := j.stage(key)
	if s == nil {
		return
	}
	s.Current, s.Total, s.Unit, s.Rate = cur, total, unit, rate
	if text != "" {
		s.Text = text
	}
	if time.Since(s.lastEmit) < 250*time.Millisecond && (total == 0 || cur < total) {
		return
	}
	s.lastEmit = time.Now()
	x := *s
	m.emitLocked(j.ID, Event{Type: "progress", Data: &x})
}

func (m *Manager) logFile(id string) *os.File {
	if f, ok := m.logs[id]; ok {
		return f
	}
	f, err := os.OpenFile(filepath.Join(m.st.JobDir(id), "build.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	m.logs[id] = f
	return f
}

func (m *Manager) closeLog(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.logs[id]; ok {
		f.Close()
		delete(m.logs, id)
	}
}

func (m *Manager) log(j *Job, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f := m.logFile(j.ID); f != nil {
		f.WriteString(line + "\n")
	}
	m.emitLocked(j.ID, Event{Type: "log", Data: line})
}

// LogTail 傳回 build.log 的最後 n 行。
func (m *Manager) LogTail(id string, n int) []string {
	f, err := os.Open(filepath.Join(m.st.JobDir(id), "build.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	ring := make([]string, 0, n)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		if len(ring) == n {
			ring = ring[1:]
		}
		ring = append(ring, sc.Text())
	}
	return ring
}

// ArtifactPath 傳回可下載檔的實際路徑（只允許 job 的產出清單中的檔名）。
func (m *Manager) ArtifactPath(id, name string) (string, bool) {
	j := m.Get(id)
	if j == nil {
		return "", false
	}
	for _, a := range j.Artifacts {
		if a.Name == name {
			if a.Kind == "log" || a.Kind == "report" {
				return filepath.Join(m.st.JobDir(id), name), true
			}
			return filepath.Join(m.st.JobDir(id), "out", name), true
		}
	}
	return "", false
}

func (m *Manager) prune() {
	m.st.PruneJobs(m.cfg.JobKeepCount, m.cfg.JobKeepDays, func(id string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		j, ok := m.jobs[id]
		return ok && Active(j.State)
	}, func(id string) time.Time {
		m.mu.Lock()
		defer m.mu.Unlock()
		if j, ok := m.jobs[id]; ok {
			return j.UpdatedAt
		}
		return time.Time{}
	})
	m.mu.Lock()
	for id := range m.jobs {
		if _, err := os.Stat(m.st.JobDir(id)); err != nil {
			delete(m.jobs, id)
		}
	}
	m.mu.Unlock()
}

// jobReporter 把 base image 建置進度轉成 job 的「準備環境」階段。
type jobReporter struct {
	m *Manager
	j *Job
}

func (r jobReporter) ensureEnvStages() {
	r.m.mu.Lock()
	has := r.j.stage("pull") != nil
	if !has {
		r.j.Stages = append(newEnvStages(), r.j.Stages...)
		if r.j.State == StateUploaded || r.j.State == StateAnalyzing {
			r.j.State = StatePreparingBase
		}
	}
	r.m.mu.Unlock()
}

func (r jobReporter) EnvStage(key, status, text string) {
	r.ensureEnvStages()
	r.m.setStage(r.j, key, status, text)
}

func (r jobReporter) EnvProgress(key string, cur, total int64, unit, text string, rate float64) {
	r.ensureEnvStages()
	r.m.setProgress(r.j, key, cur, total, unit, text, rate)
}

func (r jobReporter) Log(line string) { r.m.log(r.j, line) }

func (m *Manager) acquireSlot(ctx context.Context, j *Job) (func(), error) {
	select {
	case m.sem <- struct{}{}:
	default:
		m.log(j, fmt.Sprintf("排隊中：同時執行上限為 %d 個 job", cap(m.sem)))
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() { <-m.sem }, nil
}

func (m *Manager) runSpec(j *Job, r osmap.Recipe, image string) engine.RunSpec {
	spec := engine.RunSpec{
		Image:    image,
		Env:      ProxyEnv(),
		Binds:    []string{m.st.JobDir(j.ID) + ":/work:Z"},
		Platform: osmap.Platform(r.Arch),
		CPUs:     m.cfg.CPUs,
		Labels:   map[string]string{"srpm-rebuild.job": j.ID},
	}
	if m.cfg.MemoryMB > 0 {
		spec.MemoryBytes = int64(m.cfg.MemoryMB) << 20
	}
	if m.cfg.DnfCache {
		dir := "/var/cache/dnf"
		if r.Target.PkgMgr() == "yum" {
			dir = "/var/cache/yum"
		}
		spec.Volumes = []string{CacheVolumePrefix + r.Slug() + ":" + dir}
	}
	return spec
}

func (m *Manager) ensureBase(ctx context.Context, j *Job, eng *engine.Client) (osmap.Recipe, error) {
	r, err := m.Bases.Ensure(ctx, eng, j.Target, j.Options.Arch, false, jobReporter{m, j})
	if err != nil {
		return r, err
	}
	m.mu.Lock()
	j.BaseImage = r.BaseImage()
	m.mu.Unlock()
	return r, nil
}

func (m *Manager) scriptCtx(j *Job) scriptCtx {
	return scriptCtx{PM: j.Target.PkgMgr(), SRPM: j.SRPM.File, Spec: j.SRPM.Spec, Opts: j.Options, HasExtra: len(j.Extras) > 0}
}

// runAnalysis：準備 base → 解開 SRPM、比對 BuildRequires → 等待確認。
func (m *Manager) runAnalysis(ctx context.Context, j *Job) error {
	eng := m.Engine()
	if eng == nil {
		return errors.New("容器引擎尚未就緒")
	}
	release, err := m.acquireSlot(ctx, j)
	if err != nil {
		return err
	}
	defer release()

	m.log(j, fmt.Sprintf("==== %s → %s（%s）====", j.SRPM.Name+"-"+j.SRPM.Version+"-"+j.SRPM.Release, j.Target.Label, j.Options.Arch))
	r, err := m.ensureBase(ctx, j, eng)
	if err != nil {
		return err
	}
	m.Bases.Acquire(r.Tag())
	defer m.Bases.Release(r.Tag())

	m.setState(j, StateAnalyzing)
	m.setStage(j, "analyze", StageRunning, "解開 SRPM")
	m.log(j, "==== 分析 BuildRequires ====")
	var items []DepItem
	var note, spec, failWhy string
	addedBR := map[string]bool{}
	for _, x := range j.Options.ExtraBuildRequires {
		addedBR[x] = true
	}
	spec2 := m.runSpec(j, r, r.BaseImage())
	spec2.Cmd = []string{"/bin/bash", "-c", analysisScript(m.scriptCtx(j))}
	code, _, err := eng.Run(ctx, spec2, func(line string) {
		cmd, args, ok := ParseMarker(line)
		if !ok {
			m.log(j, line)
			return
		}
		switch cmd {
		case "spec":
			if len(args) > 0 {
				spec = args[0]
			}
		case "step":
			switch strings.Join(args, " ") {
			case "buildrequires":
				m.setProgress(j, "analyze", 0, 0, "", "取得 BuildRequires", 0)
			case "repoquery":
				m.setProgress(j, "analyze", 0, 0, "", "查詢目標 repo", 0)
			}
		case "progress":
			if len(args) == 2 {
				var n, t int64
				fmt.Sscan(args[0], &n)
				fmt.Sscan(args[1], &t)
				m.setProgress(j, "analyze", n, t, "deps", "比對相依", 0)
			}
		case "note":
			note = "rpmspec 無法解析 spec，改用 SRPM 檔頭中的 BuildRequires（未依目標環境巨集展開）"
		case "fail":
			failWhy = strings.Join(args, " ")
		case "dep":
			if len(args) >= 2 {
				it := newDepItem(args)
				it.Added = addedBR[it.Req]
				items = append(items, it)
			}
		}
	})
	if err != nil {
		return err
	}
	if code != 0 {
		switch failWhy {
		case "extract":
			return errors.New("解開 SRPM 失敗（詳見 log）")
		case "nospec":
			return errors.New("SRPM 中找不到 spec 檔")
		}
		return fmt.Errorf("分析失敗（結束碼 %d，詳見 log）", code)
	}
	a := &Analysis{Items: items, Note: note}
	for _, it := range items {
		if it.Status == DepVersion || it.Status == DepMissing || it.Status == DepUsrMove {
			a.Issues++
		}
	}
	m.mu.Lock()
	j.Analysis = a
	if spec != "" {
		j.SRPM.Spec = spec
	}
	m.mu.Unlock()
	m.log(j, fmt.Sprintf("分析完成：%d 項 BuildRequires，%d 項有問題", len(items), a.Issues))
	m.setStage(j, "analyze", StageDone, fmt.Sprintf("%d 項，%d 項有問題", len(items), a.Issues))
	m.setState(j, StateAwaitingConfirm)
	return nil
}

func newDepItem(args []string) DepItem {
	it := DepItem{Req: args[0], Status: args[1]}
	if len(args) > 2 {
		it.Available = args[2]
	}
	it.Name, it.Op, it.Version = rpm.ParseDep(it.Req)
	switch it.Status {
	case DepVersion:
		it.Suggest = specedit.Relax
	case DepMissing:
		it.Suggest = "" // 預設不動：通常應上傳額外相依或開 EPEL；使用者可自行選擇移除
	case DepUsrMove:
		it.Suggest = specedit.UsrMove
	}
	return it
}

// runBuild：修改 spec → 安裝相依 → rpmbuild → 安裝驗證。
func (m *Manager) runBuild(ctx context.Context, j *Job) error {
	eng := m.Engine()
	if eng == nil {
		return errors.New("容器引擎尚未就緒")
	}
	release, err := m.acquireSlot(ctx, j)
	if err != nil {
		return err
	}
	defer release()
	dir := m.st.JobDir(j.ID)

	// 1. 修改 spec（每次都從原始 spec 開始，重新編譯時結果一致）
	m.mu.Lock()
	specName, opts := j.SRPM.Spec, j.Options
	decisions := map[string]specedit.Action{}
	for k, v := range j.Decisions {
		decisions[k] = v
	}
	for _, x := range opts.ExtraBuildRequires {
		delete(decisions, x) // 額外加入的不在 spec 中
	}
	macros := map[string]string{"name": j.SRPM.Name, "version": j.SRPM.Version, "release": j.SRPM.Release}
	m.mu.Unlock()
	if specName == "" {
		return errors.New("找不到 spec 檔名，請重新上傳")
	}
	specPath := filepath.Join(dir, "rpmbuild", "SPECS", specName)
	origPath := specPath + ".orig"
	if _, err := os.Stat(origPath); err != nil {
		b, err := os.ReadFile(specPath)
		if err != nil {
			return fmt.Errorf("讀取 spec 失敗：%w", err)
		}
		if err := os.WriteFile(origPath, b, 0o644); err != nil {
			return err
		}
	}
	orig, err := os.ReadFile(origPath)
	if err != nil {
		return err
	}
	res, err := specedit.Apply(string(orig), decisions, macros, opts.ReleaseSuffix)
	if err != nil {
		return err
	}
	if err := os.WriteFile(specPath, []byte(res.Spec), 0o644); err != nil {
		return fmt.Errorf("寫入 spec 失敗：%w", err)
	}
	m.mu.Lock()
	j.SpecChanges, j.SpecNotFound = res.Changes, res.NotFound
	m.mu.Unlock()
	m.log(j, "==== 修改 spec ====")
	if len(res.Changes) == 0 {
		m.log(j, "（spec 不需修改）")
	}
	for _, c := range res.Changes {
		m.log(j, "  "+c)
	}
	for _, n := range res.NotFound {
		m.log(j, "  ⚠ spec 中找不到 "+n+"（可能由巨集產生），未修改")
	}

	// 2. 確保 base 存在（可能在等待確認期間被清掉）
	r, err := m.ensureBase(ctx, j, eng)
	if err != nil {
		return err
	}
	m.Bases.Acquire(r.Tag())
	defer m.Bases.Release(r.Tag())

	// 3. 安裝相依 + rpmbuild
	m.setState(j, StateInstallingDeps)
	m.setStage(j, "deps", StageRunning, "")
	m.log(j, "==== 安裝 BuildRequires ====")
	histKey := j.SRPM.Name + "|" + r.Slug()
	if est := m.st.LastDuration(histKey); est > 0 {
		m.mu.Lock()
		j.stage("rpmbuild").EstimateSec = int(est.Seconds())
		m.mu.Unlock()
	}
	current := "deps"
	var buildStart time.Time
	failWhy, hint := "", ""
	spec := m.runSpec(j, r, r.BaseImage())
	spec.Cmd = []string{"/bin/bash", "-c", buildScript(m.scriptCtx(j))}
	code, _, err := eng.Run(ctx, spec, func(line string) {
		cmd, args, ok := ParseMarker(line)
		if ok {
			switch cmd {
			case "step":
				if len(args) > 0 && args[0] == "rpmbuild" {
					m.setStage(j, "deps", StageDone, "")
					m.setState(j, StateBuilding)
					m.setStage(j, "rpmbuild", StageRunning, "%prep")
					m.log(j, "==== rpmbuild ====")
					current, buildStart = "rpmbuild", time.Now()
				}
			case "fail":
				failWhy = strings.Join(args, " ")
			}
			return
		}
		m.log(j, line)
		if current == "rpmbuild" && hint == "" {
			hint = BuildHint(line)
		}
		switch current {
		case "deps":
			if p, ok := ParsePkgLine(line); ok && (p.Phase == "install" || p.Phase == "download") {
				verb := "installing "
				if p.Phase == "download" {
					verb = "下載 "
				}
				m.setProgress(j, "deps", int64(p.Current), int64(p.Total), "pkgs", verb+p.Package, 0)
			}
		case "rpmbuild":
			if ph, ok := ParseRpmbuildPhase(line); ok {
				m.setProgress(j, "rpmbuild", 0, 0, "", ph, 0)
			}
		}
	})
	if err != nil {
		return err
	}
	if code != 0 {
		switch failWhy {
		case "extra":
			return errors.New("安裝額外上傳的相依 RPM 失敗（詳見 log）")
		case "extrabr":
			return errors.New("安裝額外 BuildRequires 失敗：目標 repo 找不到其中的套件（詳見 log）")
		case "deps":
			return errors.New("安裝 BuildRequires 失敗：目標 repo 無法滿足部分相依（詳見 log，可回到分析結果放寬／移除，或上傳額外相依 RPM）")
		}
		if hint != "" {
			return fmt.Errorf("rpmbuild 失敗（結束碼 %d）：%s", code, hint)
		}
		return fmt.Errorf("rpmbuild 失敗（結束碼 %d，詳見 log）", code)
	}
	if !buildStart.IsZero() {
		m.st.SetDuration(histKey, time.Since(buildStart))
	}
	m.setStage(j, "rpmbuild", StageDone, "")

	// 4. 安裝驗證（乾淨的目標環境，不含編譯工具）
	m.setState(j, StateVerifying)
	m.setStage(j, "verify", StageRunning, "")
	m.log(j, "==== 安裝驗證（"+r.TargetImage()+"）====")
	var vlog []string
	vres := ""
	vs := m.runSpec(j, r, r.TargetImage())
	if d, err := eng.ImageInspect(ctx, r.TargetImage()); err == nil {
		vs.Image = d.ID
	}
	vs.Cmd = []string{"/bin/bash", "-c", verifyScript(m.scriptCtx(j))}
	if _, _, err := eng.Run(ctx, vs, func(line string) {
		if cmd, args, ok := ParseMarker(line); ok {
			if cmd == "verify" && len(args) > 0 {
				vres = args[0]
			}
			return
		}
		vlog = append(vlog, line)
		m.log(j, line)
	}); err != nil {
		return err
	}
	report := &VerifyReport{OK: vres == "ok", Skipped: vres == "nopkg"}
	reProblem := regexp.MustCompile(`(?i)(nothing provides|requires|conflict|cannot install|error:|problem)`)
	for _, l := range vlog {
		if strings.HasPrefix(l, "==> 試裝：") {
			report.Packages = strings.Fields(strings.TrimPrefix(l, "==> 試裝："))
			continue
		}
		if !report.OK && reProblem.MatchString(l) {
			report.Problems = append(report.Problems, strings.TrimSpace(l))
		}
	}
	if !report.OK && !report.Skipped && len(report.Problems) == 0 {
		report.Problems = []string{"無法判斷試裝結果，請查看 log"}
	}
	m.writeReport(j, report, vlog)
	if report.OK || report.Skipped {
		m.setStage(j, "verify", StageDone, "")
	} else {
		m.setStage(j, "verify", StageFailed, fmt.Sprintf("%d 個問題", len(report.Problems)))
	}

	// 5. 產出清單
	arts := m.collectArtifacts(j)
	m.mu.Lock()
	j.Verify = report
	j.Artifacts = arts
	j.State = StateDone
	m.mu.Unlock()
	if report.OK {
		m.log(j, "✔ 完成，安裝驗證通過")
	} else if report.Skipped {
		m.log(j, "✔ 完成（沒有可試裝的二進位 RPM）")
	} else {
		m.log(j, "⚠ 完成，但安裝驗證失敗：")
		for _, p := range report.Problems {
			m.log(j, "  "+p)
		}
	}
	m.save(j)
	m.mu.Lock()
	m.emitLocked(j.ID, Event{Type: "done", Data: j.clone()})
	m.mu.Unlock()
	return nil
}

func (m *Manager) writeReport(j *Job, r *VerifyReport, vlog []string) {
	var b strings.Builder
	fmt.Fprintf(&b, "srpm-rebuild 安裝驗證報告\n\n")
	fmt.Fprintf(&b, "套件：%s-%s-%s\n目標：%s（%s）\n時間：%s\n\n", j.SRPM.Name, j.SRPM.Version, j.SRPM.Release, j.Target.Label, j.Options.Arch, time.Now().Format(time.RFC3339))
	switch {
	case r.Skipped:
		b.WriteString("結果：略過（沒有可試裝的二進位 RPM）\n")
	case r.OK:
		b.WriteString("結果：✔ 通過（所有相依都可由目標 repo 滿足）\n")
	default:
		b.WriteString("結果：✘ 失敗，以下相依無法解開：\n")
		for _, p := range r.Problems {
			b.WriteString("  - " + p + "\n")
		}
	}
	if len(r.Packages) > 0 {
		b.WriteString("\n試裝套件：\n")
		for _, p := range r.Packages {
			b.WriteString("  " + p + "\n")
		}
	}
	if len(j.SpecChanges) > 0 {
		b.WriteString("\nspec 變更：\n")
		for _, c := range j.SpecChanges {
			b.WriteString("  " + c + "\n")
		}
	}
	b.WriteString("\n---- 試裝輸出 ----\n")
	b.WriteString(strings.Join(vlog, "\n"))
	b.WriteString("\n")
	_ = os.WriteFile(filepath.Join(m.st.JobDir(j.ID), "verify-report.txt"), []byte(b.String()), 0o644)
}

func (m *Manager) collectArtifacts(j *Job) []Artifact {
	dir := m.st.JobDir(j.ID)
	var out []Artifact
	ents, _ := os.ReadDir(filepath.Join(dir, "out"))
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".rpm") {
			continue
		}
		info, _ := e.Info()
		kind := "rpm"
		if strings.HasSuffix(e.Name(), ".src.rpm") {
			kind = "srpm"
		}
		out = append(out, Artifact{Name: e.Name(), Size: info.Size(), Kind: kind})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Kind != out[b].Kind {
			return out[a].Kind == "rpm"
		}
		return out[a].Name < out[b].Name
	})
	for _, f := range []struct{ name, kind string }{{"build.log", "log"}, {"verify-report.txt", "report"}} {
		if info, err := os.Stat(filepath.Join(dir, f.name)); err == nil {
			out = append(out, Artifact{Name: f.name, Size: info.Size(), Kind: f.kind})
		}
	}
	return out
}

// WaitDone 等待 job 離開執行狀態（CLI 用），期間把事件交給 fn。
func (m *Manager) WaitDone(ctx context.Context, id string, fn func(Event)) *Job {
	ch, unsub := m.Subscribe(id)
	defer unsub()
	for {
		if j := m.Get(id); j != nil && !Active(j.State) {
			// 把殘留的事件送完
			for {
				select {
				case ev := <-ch:
					fn(ev)
				default:
					return j
				}
			}
		}
		select {
		case ev := <-ch:
			fn(ev)
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return m.Get(id)
		}
	}
}
