// Package server 提供 Web 介面與 HTTP API（第 9.3 節）。
package server

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/doctor"
	"github.com/leoyu0607/srpm-rebuild/internal/engine"
	"github.com/leoyu0607/srpm-rebuild/internal/job"
	"github.com/leoyu0607/srpm-rebuild/internal/osmap"
	"github.com/leoyu0607/srpm-rebuild/internal/specedit"
)

// Server 是 Web 服務。
type Server struct {
	m       *job.Manager
	sys     doctor.System
	docOpts doctor.Options
	static  fs.FS
	maxMB   int

	mu  sync.Mutex
	doc *doctor.Result
}

// New 建立服務。static 是前端靜態檔。
func New(m *job.Manager, sys doctor.System, docOpts doctor.Options, static fs.FS, maxUploadMB int) *Server {
	return &Server{m: m, sys: sys, docOpts: docOpts, static: static, maxMB: maxUploadMB}
}

// Recheck 重新執行環境檢測，並依結果更新容器引擎。
func (s *Server) Recheck(ctx context.Context) *doctor.Result {
	r := doctor.Run(ctx, s.sys, s.docOpts)
	if r.Ready {
		c := engine.New(r.Socket)
		c.Kind = r.Engine
		s.m.SetEngine(c)
	} else {
		s.m.SetEngine(nil)
	}
	s.mu.Lock()
	s.doc = r
	s.mu.Unlock()
	return r
}

// SetDoctor 設定已執行過的檢測結果（啟動時用）。
func (s *Server) SetDoctor(r *doctor.Result) {
	s.mu.Lock()
	s.doc = r
	s.mu.Unlock()
}

func (s *Server) doctor() *doctor.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doc
}

// Handler 傳回 HTTP handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/doctor", s.getDoctor)
	mux.HandleFunc("POST /api/doctor/recheck", s.recheck)
	mux.HandleFunc("GET /api/os", s.getOS)
	mux.HandleFunc("GET /api/jobs", s.listJobs)
	mux.HandleFunc("POST /api/jobs", s.createJob)
	mux.HandleFunc("GET /api/jobs/{id}", s.getJob)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.deleteJob)
	mux.HandleFunc("POST /api/jobs/{id}/build", s.buildJob)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("GET /api/jobs/{id}/events", s.events)
	mux.HandleFunc("GET /api/jobs/{id}/log", s.fullLog)
	mux.HandleFunc("GET /api/jobs/{id}/artifacts", s.zipArtifacts)
	mux.HandleFunc("GET /api/jobs/{id}/artifacts/{name}", s.artifact)
	mux.HandleFunc("GET /api/images", s.listImages)
	mux.HandleFunc("DELETE /api/images/{tag}", s.deleteImage)
	mux.HandleFunc("POST /api/images/prepare", s.prepareImage)
	mux.Handle("GET /", http.FileServerFS(s.static))
	return csrfGuard(mux)
}

// csrfGuard：會改變狀態的請求必須帶自訂標頭（瀏覽器跨站請求無法任意加標頭），避免其他網站對本機服務發出請求。
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Requested-With") != "srpm-rebuild" {
			writeErr(w, http.StatusForbidden, errors.New("缺少 X-Requested-With 標頭"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func (s *Server) getDoctor(w http.ResponseWriter, r *http.Request) {
	d := s.doctor()
	if d == nil {
		d = s.Recheck(r.Context())
	}
	writeJSON(w, d)
}

func (s *Server) recheck(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.Recheck(r.Context()))
}

func (s *Server) getOS(w http.ResponseWriter, r *http.Request) {
	have := map[string]bool{}
	for _, m := range s.m.Store().Images() {
		have[m.Slug] = true
	}
	type target struct {
		osmap.Target
		Ready []string `json:"ready"` // 已有 base 環境的架構
	}
	var ts []target
	for _, t := range s.m.Catalog().List() {
		x := target{Target: t, Ready: []string{}}
		for _, a := range osmap.Arches {
			if have[t.BuildDistro+"-"+t.Minor+"-"+a] {
				x.Ready = append(x.Ready, a)
			}
		}
		ts = append(ts, x)
	}
	writeJSON(w, map[string]any{"distros": osmap.Distros, "targets": ts, "arches": osmap.Arches})
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.m.List()) }

func splitList(v string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	if d := s.doctor(); d == nil || !d.Ready {
		writeErr(w, http.StatusServiceUnavailable, errors.New("環境檢查未通過，編譯功能暫時停用"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(s.maxMB+64)<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("上傳失敗：%w", err))
		return
	}
	defer r.MultipartForm.RemoveAll()
	f, hdr, err := r.FormFile("srpm")
	if err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("請選擇 SRPM 檔案"))
		return
	}
	defer f.Close()
	var extras []job.Upload
	for _, eh := range r.MultipartForm.File["extra"] {
		ef, err := eh.Open()
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		defer ef.Close()
		extras = append(extras, job.Upload{Name: eh.Filename, R: ef})
	}
	var defines []string
	for _, l := range strings.Split(r.FormValue("defines"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			defines = append(defines, l)
		}
	}
	o := job.Options{
		OS:            r.FormValue("os"),
		Arch:          r.FormValue("arch"),
		EPEL:          r.FormValue("epel") != "",
		NoCheck:       r.FormValue("nocheck") != "",
		ReleaseSuffix: strings.TrimSpace(r.FormValue("release_suffix")),
		Defines:       defines,
		With:          splitList(r.FormValue("with")),
		Without:       splitList(r.FormValue("without")),

		ExtraBuildRequires: splitList(r.FormValue("extra_buildrequires")),
	}
	j, err := s.m.Create(job.Upload{Name: hdr.Filename, R: f}, extras, o)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, j)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j := s.m.Get(r.PathValue("id"))
	if j == nil {
		writeErr(w, http.StatusNotFound, errors.New("找不到 job"))
		return
	}
	writeJSON(w, j)
}

func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	if err := s.m.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) buildJob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decisions          map[string]specedit.Action `json:"decisions"`
		ExtraBuildRequires *[]string                  `json:"extra_buildrequires"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil && err != io.EOF {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.m.Confirm(r.PathValue("id"), job.ConfirmRequest{Decisions: body.Decisions, ExtraBuildRequires: body.ExtraBuildRequires}); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, s.m.Get(r.PathValue("id")))
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	if err := s.m.Cancel(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// events 以 SSE 推送 job 事件；連線時先送目前狀態與 log 尾端，重新整理頁面也能接續顯示。
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("不支援串流"))
		return
	}
	ch, unsub := s.m.Subscribe(id)
	defer unsub()
	j := s.m.Get(id)
	if j == nil {
		writeErr(w, http.StatusNotFound, errors.New("找不到 job"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	send := func(typ string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
	}
	send("stage", j)
	send("log", map[string]any{"lines": s.m.LogTail(id, 1000), "reset": true})
	fl.Flush()

	var pending []string
	flushLogs := func() {
		if len(pending) > 0 {
			send("log", map[string]any{"lines": pending})
			pending = nil
		}
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if ev.Type == "log" {
				pending = append(pending, ev.Data.(string))
				if len(pending) < 500 {
					continue
				}
			}
			flushLogs()
			if ev.Type != "log" {
				send(ev.Type, ev.Data)
			}
			fl.Flush()
		case <-tick.C:
			if len(pending) > 0 {
				flushLogs()
				fl.Flush()
			}
		case <-keep.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

func (s *Server) fullLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.m.Get(id) == nil {
		writeErr(w, http.StatusNotFound, errors.New("找不到 job"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeFile(w, r, filepath.Join(s.m.Store().JobDir(id), "build.log"))
}

func (s *Server) artifact(w http.ResponseWriter, r *http.Request) {
	p, ok := s.m.ArtifactPath(r.PathValue("id"), r.PathValue("name"))
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("找不到檔案"))
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(p)))
	if strings.HasSuffix(p, ".txt") || strings.HasSuffix(p, ".log") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	http.ServeFile(w, r, p)
}

func (s *Server) zipArtifacts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	j := s.m.Get(id)
	if j == nil || len(j.Artifacts) == 0 {
		writeErr(w, http.StatusNotFound, errors.New("沒有可下載的檔案"))
		return
	}
	name := fmt.Sprintf("%s-%s-%s_%s_%s.zip", j.SRPM.Name, j.SRPM.Version, j.SRPM.Release, j.Options.OS, j.Options.Arch)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	zw := zip.NewWriter(w)
	defer zw.Close()
	for _, a := range j.Artifacts {
		p, ok := s.m.ArtifactPath(id, a.Name)
		if !ok {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		dir := "RPMS/"
		switch a.Kind {
		case "srpm":
			dir = "SRPMS/"
		case "log", "report":
			dir = ""
		}
		zf, err := zw.CreateHeader(&zip.FileHeader{Name: dir + a.Name, Method: zip.Store, Modified: time.Now()})
		if err == nil {
			io.Copy(zf, f)
		}
		f.Close()
	}
}

func (s *Server) listImages(w http.ResponseWriter, r *http.Request) {
	v, err := s.m.Bases.List(r.Context(), s.m.Engine())
	if err != nil {
		w.Header().Set("X-Warning", "engine")
		writeJSON(w, map[string]any{"images": v.Images, "volumes": v.Volumes, "used": v.Used, "limit": v.Limit, "building": v.Building, "error": err.Error()})
		return
	}
	writeJSON(w, v)
}

func (s *Server) deleteImage(w http.ResponseWriter, r *http.Request) {
	if err := s.m.Bases.Delete(r.Context(), s.m.Engine(), r.PathValue("tag")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) prepareImage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OS    string `json:"os"`
		Arch  string `json:"arch"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, ok := s.m.Catalog().Lookup(body.OS)
	if !ok || !osmap.ValidArch(body.Arch) {
		writeErr(w, http.StatusBadRequest, errors.New("版本或架構不正確"))
		return
	}
	if err := s.m.Bases.Prepare(s.m.Engine(), t, body.Arch, body.Force); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// StartImageJanitor 定期（每小時）執行 LRU 清理。
func StartImageJanitor(ctx context.Context, m *job.Manager) {
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if removed := m.Bases.Cleanup(ctx, m.Engine()); len(removed) > 0 {
					log.Printf("空間超過上限，已清理：%s", strings.Join(removed, "、"))
				}
			}
		}
	}()
}
