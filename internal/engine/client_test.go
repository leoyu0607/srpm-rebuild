package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func frame(stream byte, s string) []byte {
	b := make([]byte, 8+len(s))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	copy(b[8:], s)
	return b
}

func TestDemuxLines(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "hello\nwor"))
	in.Write(frame(2, "err line\n"))
	in.Write(frame(1, "ld\r(1/2): a\n"))
	in.Write(frame(1, "tail"))
	var got []string
	demuxLines(&in, func(l string) { got = append(got, l) })
	want := []string{"hello", "err line", "world", "(1/2): a", "tail"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", got)
	}
}

func TestDecodePull(t *testing.T) {
	stream := `{"status":"Pulling from rockylinux/rockylinux","id":"8.6"}
{"status":"Pulling fs layer","id":"a"}
{"status":"Pulling fs layer","id":"b"}
{"status":"Downloading","id":"a","progressDetail":{"current":50,"total":100}}
{"status":"Downloading","id":"b","progressDetail":{"current":10,"total":300}}
{"status":"Download complete","id":"a"}
{"status":"Already exists","id":"c"}
`
	var last PullProgress
	if err := decodePull(strings.NewReader(stream), func(p PullProgress) { last = p }); err != nil {
		t.Fatal(err)
	}
	if last.Current != 110 || last.Total != 400 || last.Layers != 3 || last.Done != 2 {
		t.Fatalf("progress = %+v", last)
	}
	if err := decodePull(strings.NewReader(`{"error":"manifest unknown"}`), nil); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("err = %v", err)
	}
}

func TestSplitRef(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/library/centos:7":       "docker.io/library/centos|7",
		"localhost:5000/foo":               "localhost:5000/foo|latest",
		"srpm-rebuild/base:rocky-8.6-x-ab": "srpm-rebuild/base|rocky-8.6-x-ab",
	} {
		r, tg := SplitRef(in)
		if r+"|"+tg != want {
			t.Errorf("%s → %s|%s", in, r, tg)
		}
	}
}

// fakeAPI 模擬 Docker 相容 API 的最小子集。
type fakeAPI struct {
	mu         sync.Mutex
	startFails int // 前 N 次 start 回傳 cgroup 錯誤
	created    []map[string]any
	removed    int
	images     map[string]bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/"+APIVersion)
	switch {
	case p == "/_ping":
		w.Write([]byte("OK"))
	case p == "/version":
		w.Write([]byte(`{"Version":"4.9.4","ApiVersion":"1.41","Components":[{"Name":"Podman Engine","Version":"4.9.4"}]}`))
	case p == "/containers/create":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.created = append(f.created, body)
		w.Write([]byte(`{"Id":"c1"}`))
	case strings.HasSuffix(p, "/start"):
		if f.startFails > 0 {
			f.startFails--
			w.WriteHeader(500)
			w.Write([]byte(`{"message":"crun: opening file memory.max for writing: cgroup not delegated"}`))
			return
		}
		w.WriteHeader(204)
	case strings.HasSuffix(p, "/logs"):
		w.Write(frame(1, "line1\nline2\n"))
	case strings.HasSuffix(p, "/wait"):
		w.Write([]byte(`{"StatusCode":3}`))
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/containers/"):
		f.removed++
		w.WriteHeader(204)
	case strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		if f.images[name] {
			w.Write([]byte(`{"Id":"sha256:1"}`))
			return
		}
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"no such image"}`))
	default:
		w.WriteHeader(404)
	}
}

func startFake(t *testing.T, f *fakeAPI) *Client {
	dir, err := os.MkdirTemp("", "eng")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("此平台不支援 unix socket：", err)
	}
	srv := &http.Server{Handler: f}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); os.RemoveAll(dir) })
	return New(sock)
}

func TestRunWithCgroupFallback(t *testing.T) {
	f := &fakeAPI{startFails: 1, images: map[string]bool{}}
	c := startFake(t, f)
	if _, err := c.Version(context.Background()); err != nil || c.Kind != "podman" {
		t.Fatalf("Version: %v kind=%s", err, c.Kind)
	}
	var lines []string
	code, _, err := c.Run(context.Background(), RunSpec{Image: "x", Cmd: []string{"true"}, CPUs: 2, MemoryBytes: 1 << 30},
		func(l string) { lines = append(lines, l) })
	if err != nil || code != 3 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if len(f.created) != 2 {
		t.Fatalf("應重建一次容器，實際建立 %d 次", len(f.created))
	}
	if _, ok := f.created[1]["HostConfig"].(map[string]any)["Memory"]; ok {
		t.Error("重試時不應帶記憶體限制")
	}
	if len(lines) != 3 || lines[1] != "line1" {
		t.Errorf("lines = %q", lines)
	}
	if f.removed < 2 {
		t.Errorf("容器未清除（removed=%d）", f.removed)
	}
}

func TestImageInspectLocalhost(t *testing.T) {
	f := &fakeAPI{images: map[string]bool{"localhost/srpm-rebuild/base:t": true}}
	c := startFake(t, f)
	if _, err := c.ImageInspect(context.Background(), "srpm-rebuild/base:t"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ImageInspect(context.Background(), "nope:1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
