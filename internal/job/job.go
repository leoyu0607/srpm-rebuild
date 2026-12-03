// Package job 實作重編 job 的狀態機、佇列、base image 管理與進度解析。
package job

import (
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/specedit"
)

// Job 狀態（第 9.4 節）。
const (
	StateUploaded        = "uploaded"
	StatePreparingBase   = "preparing_base"
	StateAnalyzing       = "analyzing"
	StateAwaitingConfirm = "awaiting_confirm"
	StateInstallingDeps  = "installing_deps"
	StateBuilding        = "building"
	StateVerifying       = "verifying"
	StateDone            = "done"
	StateFailed          = "failed"
)

// StateLabel 是狀態的中文名稱。
var StateLabel = map[string]string{
	StateUploaded:        "已上傳",
	StatePreparingBase:   "準備環境",
	StateAnalyzing:       "分析中",
	StateAwaitingConfirm: "等待確認",
	StateInstallingDeps:  "安裝相依",
	StateBuilding:        "編譯中",
	StateVerifying:       "安裝驗證",
	StateDone:            "完成",
	StateFailed:          "失敗",
}

// Active 表示 job 正在背景執行。
func Active(state string) bool {
	switch state {
	case StateDone, StateFailed, StateAwaitingConfirm:
		return false
	}
	return true
}

// 階段狀態。
const (
	StagePending = "pending"
	StageRunning = "running"
	StageDone    = "done"
	StageFailed  = "failed"
	StageSkipped = "skipped"
)

// Stage 是畫面上的一個進度階段。
type Stage struct {
	Key         string     `json:"key"`
	Group       string     `json:"group"` // env（準備環境）/ job（重編）
	Label       string     `json:"label"`
	Status      string     `json:"status"`
	Current     int64      `json:"current,omitempty"`
	Total       int64      `json:"total,omitempty"`
	Unit        string     `json:"unit,omitempty"` // bytes / pkgs / deps
	Text        string     `json:"text,omitempty"`
	Rate        float64    `json:"rate,omitempty"` // bytes/s（pull 用）
	EstimateSec int        `json:"estimate_sec,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`

	lastEmit time.Time
}

// Options 是使用者選擇的編譯選項。
type Options struct {
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	EPEL          bool     `json:"epel"`
	NoCheck       bool     `json:"nocheck"`
	ReleaseSuffix string   `json:"release_suffix"`
	Defines       []string `json:"defines"`
	With          []string `json:"with"`
	Without       []string `json:"without"`
	// ExtraBuildRequires 是 spec 沒宣告、但編譯需要的套件（從目標 repo 安裝），例如 pam-devel
	ExtraBuildRequires []string `json:"extra_buildrequires,omitempty"`
}

// SRPMInfo 是上傳的 SRPM 資訊（由檔頭解析）。
type SRPMInfo struct {
	File    string `json:"file"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Release string `json:"release"`
	Epoch   string `json:"epoch,omitempty"`
	Size    int64  `json:"size"`
	Spec    string `json:"spec"`
}

// ExtraRPM 是額外上傳的相依 RPM。
type ExtraRPM struct {
	File string `json:"file"`
	NVRA string `json:"nvra"`
}

// 分析結果狀態。
const (
	DepOK      = "ok"      // ✅ 可滿足
	DepVersion = "version" // ⚠️ 版本不足
	DepMissing = "missing" // ❌ repo 找不到
	DepRich    = "rich"    // 條件式相依，無法自動判斷
	DepUsrMove = "usrmove" // ⚠️ /bin、/sbin 路徑在目標上已併入 /usr，改用 /usr 路徑即可滿足
)

// DepItem 是一筆 BuildRequires 的分析結果。
type DepItem struct {
	Req       string          `json:"req"`
	Name      string          `json:"name"`
	Op        string          `json:"op,omitempty"`
	Version   string          `json:"version,omitempty"`
	Status    string          `json:"status"`
	Available string          `json:"available,omitempty"` // repo 中最新的提供者
	Suggest   specedit.Action `json:"suggest,omitempty"`
	Added     bool            `json:"added,omitempty"` // 由「額外 BuildRequires」加入，不在 spec 中
}

// Analysis 是分析步驟的結果。
type Analysis struct {
	Items  []DepItem `json:"items"`
	Issues int       `json:"issues"`
	Note   string    `json:"note,omitempty"`
}

// VerifyReport 是安裝驗證結果。
type VerifyReport struct {
	OK       bool     `json:"ok"`
	Skipped  bool     `json:"skipped,omitempty"`
	Packages []string `json:"packages,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// Artifact 是可下載的產出檔。
type Artifact struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Kind string `json:"kind"` // rpm / srpm / log / report
}

// Job 是一次重編工作。
type Job struct {
	ID           string                     `json:"id"`
	State        string                     `json:"state"`
	StateLabel   string                     `json:"state_label"`
	Error        string                     `json:"error,omitempty"`
	CreatedAt    time.Time                  `json:"created_at"`
	UpdatedAt    time.Time                  `json:"updated_at"`
	Options      Options                    `json:"options"`
	Target       osmap.Target               `json:"target"`
	SRPM         SRPMInfo                   `json:"srpm"`
	Extras       []ExtraRPM                 `json:"extras,omitempty"`
	Stages       []*Stage                   `json:"stages"`
	Analysis     *Analysis                  `json:"analysis,omitempty"`
	Decisions    map[string]specedit.Action `json:"decisions,omitempty"`
	SpecChanges  []string                   `json:"spec_changes,omitempty"`
	SpecNotFound []string                   `json:"spec_not_found,omitempty"`
	BaseImage    string                     `json:"base_image,omitempty"`
	Verify       *VerifyReport              `json:"verify,omitempty"`
	Artifacts    []Artifact                 `json:"artifacts,omitempty"`
}

func (j *Job) stage(key string) *Stage {
	for _, s := range j.Stages {
		if s.Key == key {
			return s
		}
	}
	return nil
}

// clone 複製一份可以安全在鎖外序列化的 job。
func (j *Job) clone() *Job {
	c := *j
	c.Stages = make([]*Stage, len(j.Stages))
	for i, s := range j.Stages {
		x := *s
		c.Stages[i] = &x
	}
	return &c
}

var envStages = []struct{ Key, Label string }{
	{"pull", "拉取 image"},
	{"repo", "設定 repo"},
	{"tools", "安裝編譯工具"},
	{"commit", "儲存環境"},
}

var jobStages = []struct{ Key, Label string }{
	{"analyze", "分析相依"},
	{"deps", "安裝相依"},
	{"rpmbuild", "rpmbuild"},
	{"verify", "安裝驗證"},
}

func newJobStages() []*Stage {
	var out []*Stage
	for _, s := range jobStages {
		out = append(out, &Stage{Key: s.Key, Group: "job", Label: s.Label, Status: StagePending})
	}
	return out
}

func newEnvStages() []*Stage {
	var out []*Stage
	for _, s := range envStages {
		out = append(out, &Stage{Key: s.Key, Group: "env", Label: s.Label, Status: StagePending})
	}
	return out
}
