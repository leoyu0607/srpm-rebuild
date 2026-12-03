// Package store 管理 ~/.srpm-rebuild 底下的 job 目錄、image 使用紀錄與編譯時間紀錄（JSON 檔）。
package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Store 是資料目錄。
type Store struct {
	Dir string
	mu  sync.Mutex
}

// Open 建立（必要時）資料目錄。
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
		return nil, err
	}
	return &Store{Dir: dir}, nil
}

// JobsDir 是所有 job 的上層目錄。
func (s *Store) JobsDir() string { return filepath.Join(s.Dir, "jobs") }

// JobDir 是單一 job 的目錄。
func (s *Store) JobDir(id string) string { return filepath.Join(s.Dir, "jobs", id) }

// WriteJSON 以「寫暫存檔再改名」的方式原子寫入。
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadJSON 讀取 JSON 檔。
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// JobIDs 列出所有 job 目錄名稱（新到舊）。
func (s *Store) JobIDs() []string {
	ents, _ := os.ReadDir(s.JobsDir())
	var ids []string
	for _, e := range ents {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids
}

// RemoveJob 刪除 job 目錄。
func (s *Store) RemoveJob(id string) error { return os.RemoveAll(s.JobDir(id)) }

// PruneJobs 依「保留最近 N 筆」與「保留 N 天」刪除舊 job；active 為 true 的不刪。
// updated 傳回 job 最後更新時間。
func (s *Store) PruneJobs(keepCount, keepDays int, active func(id string) bool, updated func(id string) time.Time) []string {
	ids := s.JobIDs()
	var removed []string
	cutoff := time.Now().AddDate(0, 0, -keepDays)
	for i, id := range ids {
		if active != nil && active(id) {
			continue
		}
		old := keepDays > 0 && updated != nil && updated(id).Before(cutoff)
		over := keepCount > 0 && i >= keepCount
		if old || over {
			if s.RemoveJob(id) == nil {
				removed = append(removed, id)
			}
		}
	}
	return removed
}

// ImageMeta 是 base image 的使用紀錄。
type ImageMeta struct {
	Tag      string    `json:"tag"`
	Slug     string    `json:"slug"`
	Label    string    `json:"label"`
	Vault    bool      `json:"vault"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
}

func (s *Store) imagesPath() string { return filepath.Join(s.Dir, "images.json") }

// Images 讀取所有 image 紀錄（key 為 tag）。
func (s *Store) Images() map[string]ImageMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.images()
}

func (s *Store) images() map[string]ImageMeta {
	m := map[string]ImageMeta{}
	_ = ReadJSON(s.imagesPath(), &m)
	return m
}

// PutImage 新增或更新 image 紀錄。
func (s *Store) PutImage(meta ImageMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.images()
	m[meta.Tag] = meta
	return WriteJSON(s.imagesPath(), m)
}

// TouchImage 更新最後使用時間。
func (s *Store) TouchImage(tag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.images()
	if x, ok := m[tag]; ok {
		x.LastUsed = time.Now()
		m[tag] = x
		_ = WriteJSON(s.imagesPath(), m)
	}
}

// DeleteImage 刪除 image 紀錄。
func (s *Store) DeleteImage(tag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.images()
	delete(m, tag)
	_ = WriteJSON(s.imagesPath(), m)
}

func (s *Store) historyPath() string { return filepath.Join(s.Dir, "history.json") }

// LastDuration 傳回同一套件在同一目標上一次 rpmbuild 花費的時間（沒有紀錄時為 0）。
func (s *Store) LastDuration(key string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]float64{}
	_ = ReadJSON(s.historyPath(), &m)
	return time.Duration(m[key] * float64(time.Second))
}

// SetDuration 記錄 rpmbuild 花費的時間。
func (s *Store) SetDuration(key string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]float64{}
	_ = ReadJSON(s.historyPath(), &m)
	m[key] = max(d.Seconds(), 1) // 至少記 1 秒，避免與「沒有紀錄」混淆
	_ = WriteJSON(s.historyPath(), m)
}

// LRUItem 是空間管理的候選項目。
type LRUItem struct {
	Key      string
	Size     int64
	LastUsed time.Time
	InUse    bool
}

// SelectEvictions 從最久沒用的開始挑選，直到總大小不超過 limit；使用中的項目不會被選。
func SelectEvictions(items []LRUItem, limit int64) []string {
	var total int64
	for _, it := range items {
		total += it.Size
	}
	if limit <= 0 || total <= limit {
		return nil
	}
	sorted := append([]LRUItem(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].LastUsed.Before(sorted[j].LastUsed) })
	var out []string
	for _, it := range sorted {
		if total <= limit {
			break
		}
		if it.InUse {
			continue
		}
		out = append(out, it.Key)
		total -= it.Size
	}
	return out
}

// ErrLocked 表示資料目錄已被另一個 srpm-rebuild 行程使用。
var ErrLocked = errors.New("資料目錄正由另一個 srpm-rebuild 行程使用（例如 serve 正在執行）；請改用 Web 介面，或以 SRPM_REBUILD_HOME 指定其他資料目錄")
