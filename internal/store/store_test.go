package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSelectEvictions(t *testing.T) {
	now := time.Now()
	items := []LRUItem{
		{Key: "new", Size: 5, LastUsed: now},
		{Key: "oldest-inuse", Size: 5, LastUsed: now.Add(-3 * time.Hour), InUse: true},
		{Key: "old", Size: 5, LastUsed: now.Add(-2 * time.Hour)},
		{Key: "mid", Size: 5, LastUsed: now.Add(-1 * time.Hour)},
	}
	got := SelectEvictions(items, 10)
	if len(got) != 2 || got[0] != "old" || got[1] != "mid" {
		t.Fatalf("got %v", got)
	}
	if SelectEvictions(items, 100) != nil || SelectEvictions(items, 0) != nil {
		t.Fatal("未超過上限或不限制時不應清理")
	}
}

func TestPruneAndMeta(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"20260101-a", "20260102-b", "20260103-c", "20260104-d"} {
		os.MkdirAll(filepath.Join(s.JobsDir(), id), 0o755)
	}
	updated := func(id string) time.Time {
		if id == "20260102-b" {
			return time.Now().AddDate(0, 0, -40)
		}
		return time.Now()
	}
	removed := s.PruneJobs(2, 30, func(id string) bool { return id == "20260101-a" }, updated)
	// 保留最新 2 筆（d、c）；b 過期；a 使用中不刪
	if len(removed) != 1 || removed[0] != "20260102-b" {
		t.Fatalf("removed = %v", removed)
	}
	s.PutImage(ImageMeta{Tag: "t1", Created: time.Now()})
	before := s.Images()["t1"].LastUsed
	s.TouchImage("t1")
	if !s.Images()["t1"].LastUsed.After(before) {
		t.Error("TouchImage 沒有更新時間")
	}
	s.SetDuration("openssh|rocky-8.6", 90*time.Second)
	if s.LastDuration("openssh|rocky-8.6") != 90*time.Second {
		t.Error("LastDuration 錯誤")
	}
}

func TestLock(t *testing.T) {
	s, _ := Open(t.TempDir())
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if _, err := s.Lock(); err != ErrLocked {
			t.Fatalf("第二次取得鎖應失敗：%v", err)
		}
	}
}
