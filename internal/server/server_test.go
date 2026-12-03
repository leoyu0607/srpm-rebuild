package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/leoyu0607/srpm-rebuild/internal/config"
	"github.com/leoyu0607/srpm-rebuild/internal/doctor"
	"github.com/leoyu0607/srpm-rebuild/internal/job"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/store"
)

func newTestServer(t *testing.T) *Server {
	st, _ := store.Open(t.TempDir())
	cat, _ := osmap.NewCatalog("")
	m := job.NewManager(config.Default(), st, cat)
	static := fstest.MapFS{"index.html": {Data: []byte("<h1>srpm-rebuild</h1>")}}
	s := New(m, nil, doctor.Options{}, static, 10)
	s.SetDoctor(&doctor.Result{Ready: false})
	return s
}

func TestCSRFGuardAndBasics(t *testing.T) {
	h := newTestServer(t).Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/jobs", strings.NewReader("")))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("沒有自訂標頭的 POST 應被拒絕，得到 %d", rec.Code)
	}

	req := httptest.NewRequest("POST", "/api/jobs", strings.NewReader(""))
	req.Header.Set("X-Requested-With", "srpm-rebuild")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "環境檢查未通過") {
		t.Fatalf("環境未就緒時應停用編譯：%d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/os", nil))
	var os struct {
		Targets []struct {
			Key   string   `json:"key"`
			Ready []string `json:"ready"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &os); err != nil || len(os.Targets) < 10 {
		t.Fatalf("/api/os：%v %s", err, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if !strings.Contains(rec.Body.String(), "srpm-rebuild") {
		t.Fatalf("首頁：%s", rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/jobs/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的 job 應回 404，得到 %d", rec.Code)
	}
	_ = context.Background()
}
