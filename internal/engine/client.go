// Package engine 以標準函式庫透過 unix socket 呼叫 Docker 相容 API（podman / docker 皆可）。
package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIVersion 是使用的 Docker API 版本（podman 4+ 與 docker 20.10+ 都支援）。
const APIVersion = "v1.41"

// ErrNotFound 表示 image 或容器不存在。
var ErrNotFound = errors.New("not found")

// Client 是 Docker 相容 API 的 client。
type Client struct {
	Socket string
	Kind   string // podman / docker（Detect 後填入）
	hc     *http.Client
	stream *http.Client // 無逾時，用於 logs / pull / wait
}

// New 建立連到 socket 的 client。
func New(socket string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	tr := &http.Transport{DialContext: dial, MaxIdleConns: 10, IdleConnTimeout: 30 * time.Second}
	return &Client{
		Socket: socket,
		hc:     &http.Client{Transport: tr, Timeout: 2 * time.Minute},
		stream: &http.Client{Transport: tr},
	}
}

// APIError 是 API 回傳的錯誤。
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("容器 API 錯誤（HTTP %d）：%s", e.Status, e.Message)
}

// Is 讓 errors.Is(err, ErrNotFound) 可用於 404。
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, hc *http.Client, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://d/" + APIVersion + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var m struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &m) == nil && m.Message != "" {
			msg = m.Message
		}
		return nil, &APIError{Status: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	resp, err := c.do(ctx, c.hc, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// Ping 檢查 API 是否可用。
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, c.hc, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// VersionInfo 是 /version 的部分內容。
type VersionInfo struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Os         string `json:"Os"`
	Arch       string `json:"Arch"`
	Components []struct {
		Name    string `json:"Name"`
		Version string `json:"Version"`
	} `json:"Components"`
}

// Version 讀取版本並判斷是 podman 還是 docker。
func (c *Client) Version(ctx context.Context) (VersionInfo, error) {
	var v VersionInfo
	err := c.getJSON(ctx, "/version", nil, &v)
	if err == nil {
		c.Kind = "docker"
		for _, comp := range v.Components {
			if strings.Contains(strings.ToLower(comp.Name), "podman") {
				c.Kind = "podman"
			}
		}
	}
	return v, err
}

// Info 是 /info 的部分內容。
type Info struct {
	DockerRootDir string `json:"DockerRootDir"`
	NCPU          int    `json:"NCPU"`
	MemTotal      int64  `json:"MemTotal"`
	CgroupVersion string `json:"CgroupVersion"`
}

// Info 讀取系統資訊。
func (c *Client) Info(ctx context.Context) (Info, error) {
	var i Info
	err := c.getJSON(ctx, "/info", nil, &i)
	return i, err
}

// ImageSummary 是 image 清單中的一筆。
type ImageSummary struct {
	ID       string            `json:"Id"`
	RepoTags []string          `json:"RepoTags"`
	Size     int64             `json:"Size"`
	Created  int64             `json:"Created"`
	Labels   map[string]string `json:"Labels"`
}

// ImageList 列出所有 image。
func (c *Client) ImageList(ctx context.Context) ([]ImageSummary, error) {
	var out []ImageSummary
	err := c.getJSON(ctx, "/images/json", nil, &out)
	return out, err
}

// ImageDetail 是 image inspect 的部分內容。
type ImageDetail struct {
	ID           string   `json:"Id"`
	RepoTags     []string `json:"RepoTags"`
	Size         int64    `json:"Size"`
	Created      string   `json:"Created"`
	Architecture string   `json:"Architecture"`
}

// ImageInspect 查詢 image；不存在時回傳 ErrNotFound。
// podman 會把本機建立的 image 加上 localhost/ 前綴，兩種寫法都會嘗試。
func (c *Client) ImageInspect(ctx context.Context, ref string) (*ImageDetail, error) {
	try := []string{ref}
	if !strings.Contains(strings.SplitN(ref, "/", 2)[0], ".") && !strings.HasPrefix(ref, "localhost/") {
		try = append(try, "localhost/"+ref)
	}
	var last error
	for _, r := range try {
		var d ImageDetail
		err := c.getJSON(ctx, "/images/"+r+"/json", nil, &d)
		if err == nil {
			return &d, nil
		}
		last = err
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return nil, last
}

// ImageRemove 刪除 image。
func (c *Client) ImageRemove(ctx context.Context, ref string) error {
	resp, err := c.do(ctx, c.hc, http.MethodDelete, "/images/"+ref, url.Values{"force": {"1"}}, nil)
	if err != nil {
		if errors.Is(err, ErrNotFound) && !strings.HasPrefix(ref, "localhost/") && !strings.HasPrefix(ref, "sha256:") {
			if resp2, err2 := c.do(ctx, c.hc, http.MethodDelete, "/images/localhost/"+ref, url.Values{"force": {"1"}}, nil); err2 == nil {
				resp2.Body.Close()
				return nil
			}
		}
		return err
	}
	resp.Body.Close()
	return nil
}

// ImageTag 為 image 加上新的 tag。
func (c *Client) ImageTag(ctx context.Context, ref, repo, tag string) error {
	resp, err := c.do(ctx, c.hc, http.MethodPost, "/images/"+ref+"/tag", url.Values{"repo": {repo}, "tag": {tag}}, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PullProgress 是 pull 的整體進度。
type PullProgress struct {
	Current int64  // 已下載 bytes
	Total   int64  // 已知的總 bytes（0 表示未知）
	Layers  int    // layer 數
	Done    int    // 已完成 layer 數
	Status  string // 最後一則狀態文字
}

// SplitRef 把 "repo:tag" 拆開（tag 預設 latest）。
func SplitRef(ref string) (repo, tag string) {
	slash := strings.LastIndexByte(ref, '/')
	if i := strings.LastIndexByte(ref, ':'); i > slash {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// Pull 下載 image，fn 會收到逐步的進度（各 layer current/total 加總）。
func (c *Client) Pull(ctx context.Context, ref, platform string, fn func(PullProgress)) error {
	repo, tag := SplitRef(ref)
	q := url.Values{"fromImage": {repo}, "tag": {tag}}
	if platform != "" {
		q.Set("platform", platform)
	}
	resp, err := c.do(ctx, c.stream, http.MethodPost, "/images/create", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodePull(resp.Body, fn)
}

type layerState struct {
	cur, total int64
	done       bool
}

func decodePull(r io.Reader, fn func(PullProgress)) error {
	dec := json.NewDecoder(r)
	layers := map[string]*layerState{}
	var order []string
	var p PullProgress
	for {
		var m struct {
			Status         string                    `json:"status"`
			ID             string                    `json:"id"`
			Error          string                    `json:"error"`
			ErrorDetail    *struct{ Message string } `json:"errorDetail"`
			ProgressDetail struct {
				Current int64 `json:"current"`
				Total   int64 `json:"total"`
			} `json:"progressDetail"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("解析 pull 進度失敗：%w", err)
		}
		if m.Error != "" {
			return errors.New(m.Error)
		}
		if m.ErrorDetail != nil && m.ErrorDetail.Message != "" {
			return errors.New(m.ErrorDetail.Message)
		}
		st := strings.ToLower(m.Status)
		if m.ID != "" && !strings.Contains(st, "pulling from") && !strings.HasPrefix(st, "digest") && !strings.HasPrefix(st, "status") {
			l, ok := layers[m.ID]
			if !ok {
				l = &layerState{}
				layers[m.ID] = l
				order = append(order, m.ID)
			}
			switch {
			case strings.Contains(st, "download") && m.ProgressDetail.Total > 0,
				strings.Contains(st, "copying") && m.ProgressDetail.Total > 0:
				l.cur, l.total = m.ProgressDetail.Current, m.ProgressDetail.Total
			case strings.Contains(st, "complete"), strings.Contains(st, "already exists"), strings.Contains(st, "skipped"):
				l.done = true
				if l.total > 0 {
					l.cur = l.total
				}
			}
		}
		p = PullProgress{Status: m.Status, Layers: len(order)}
		for _, id := range order {
			l := layers[id]
			p.Current += l.cur
			p.Total += l.total
			if l.done {
				p.Done++
			}
		}
		if fn != nil {
			fn(p)
		}
	}
	return nil
}

// RunSpec 描述要執行的容器。
type RunSpec struct {
	Name        string
	Image       string
	Cmd         []string
	Env         []string
	Binds       []string // host:container[:opts]
	Volumes     []string // 具名 volume：name:container
	Platform    string
	CPUs        int
	MemoryBytes int64
	Labels      map[string]string
	Keep        bool // 結束後保留容器（例如要 commit）
}

// Run 建立並啟動容器，逐行回呼輸出，等待結束並回傳結束碼。
// ctx 取消時會強制停止容器。onLine 的 warn 參數表示這是 srpm-rebuild 自己的提示訊息。
func (c *Client) Run(ctx context.Context, spec RunSpec, onLine func(line string)) (exit int, id string, err error) {
	id, err = c.create(ctx, spec, true)
	if err != nil {
		return -1, "", err
	}
	err = c.start(ctx, id)
	if err != nil && limitsSet(spec) && looksLikeCgroupErr(err) {
		// rootless 環境（例如 WSL 無 systemd）可能不支援 cgroup 資源限制，改為不設限制重試
		c.ContainerRemove(context.Background(), id)
		if onLine != nil {
			onLine("⚠ 此環境不支援容器資源限制（cgroup），改為不限制 CPU/記憶體執行")
		}
		id, err = c.create(ctx, spec, false)
		if err == nil {
			err = c.start(ctx, id)
		}
	}
	if err != nil {
		if id != "" {
			c.ContainerRemove(context.Background(), id)
		}
		return -1, "", err
	}
	if !spec.Keep {
		defer c.ContainerRemove(context.Background(), id)
	}

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			kctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if resp, err := c.do(kctx, c.hc, http.MethodPost, "/containers/"+id+"/kill", nil, nil); err == nil {
				resp.Body.Close()
			}
		case <-stop:
		}
	}()

	// logs 用獨立 context：容器結束時串流會自然結束
	if resp, lerr := c.do(context.Background(), c.stream, http.MethodGet, "/containers/"+id+"/logs",
		url.Values{"follow": {"1"}, "stdout": {"1"}, "stderr": {"1"}}, nil); lerr == nil {
		demuxLines(resp.Body, onLine)
		resp.Body.Close()
	}

	resp, err := c.do(context.Background(), c.stream, http.MethodPost, "/containers/"+id+"/wait", nil, nil)
	if err != nil {
		return -1, id, err
	}
	defer resp.Body.Close()
	var w struct {
		StatusCode int `json:"StatusCode"`
		Error      *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return -1, id, err
	}
	if ctx.Err() != nil {
		return w.StatusCode, id, ctx.Err()
	}
	return w.StatusCode, id, nil
}

func limitsSet(s RunSpec) bool { return s.CPUs > 0 || s.MemoryBytes > 0 }

func looksLikeCgroupErr(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "cgroup") || strings.Contains(m, "cpu.max") || strings.Contains(m, "memory.max") || strings.Contains(m, "resource limit")
}

func (c *Client) create(ctx context.Context, s RunSpec, limits bool) (string, error) {
	host := map[string]any{"Binds": s.Binds}
	if len(s.Volumes) > 0 {
		host["Binds"] = append(append([]string{}, s.Binds...), s.Volumes...)
	}
	if limits {
		if s.CPUs > 0 {
			host["NanoCpus"] = int64(s.CPUs) * 1e9
		}
		if s.MemoryBytes > 0 {
			host["Memory"] = s.MemoryBytes
		}
	}
	body := map[string]any{
		"Image":      s.Image,
		"Cmd":        s.Cmd,
		"Env":        s.Env,
		"Labels":     s.Labels,
		"Tty":        false,
		"HostConfig": host,
	}
	q := url.Values{}
	if s.Name != "" {
		q.Set("name", s.Name)
	}
	if s.Platform != "" {
		q.Set("platform", s.Platform)
	}
	resp, err := c.do(ctx, c.hc, http.MethodPost, "/containers/create", q, body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return r.ID, nil
}

func (c *Client) start(ctx context.Context, id string) error {
	resp, err := c.do(ctx, c.hc, http.MethodPost, "/containers/"+id+"/start", nil, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ContainerRemove 強制刪除容器（錯誤忽略）。
func (c *Client) ContainerRemove(ctx context.Context, id string) {
	if resp, err := c.do(ctx, c.hc, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil); err == nil {
		resp.Body.Close()
	}
}

// Commit 把容器存成 image，傳回 image ID。
func (c *Client) Commit(ctx context.Context, id, repo, tag string) (string, error) {
	q := url.Values{"container": {id}, "repo": {repo}, "tag": {tag}, "pause": {"false"}}
	resp, err := c.do(ctx, c.stream, http.MethodPost, "/commit", q, map[string]any{})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		ID string `json:"Id"`
	}
	json.NewDecoder(resp.Body).Decode(&r)
	return r.ID, nil
}

// VolumeSizes 透過 /system/df 讀取具名 volume 的大小（不支援時回傳空 map）。
func (c *Client) VolumeSizes(ctx context.Context) map[string]int64 {
	var df struct {
		Volumes []struct {
			Name      string `json:"Name"`
			UsageData *struct {
				Size int64 `json:"Size"`
			} `json:"UsageData"`
		} `json:"Volumes"`
	}
	out := map[string]int64{}
	if err := c.getJSON(ctx, "/system/df", nil, &df); err != nil {
		return out
	}
	for _, v := range df.Volumes {
		if v.UsageData != nil && v.UsageData.Size > 0 {
			out[v.Name] = v.UsageData.Size
		}
	}
	return out
}

// VolumeRemove 刪除具名 volume。
func (c *Client) VolumeRemove(ctx context.Context, name string) error {
	resp, err := c.do(ctx, c.hc, http.MethodDelete, "/volumes/"+name, url.Values{"force": {"1"}}, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// demuxLines 解析非 TTY 容器 logs 的多工串流（8 bytes 標頭），以 \n 或 \r 分行回呼。
func demuxLines(r io.Reader, onLine func(string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	var pending [3][]byte
	emit := func(stream int, b []byte) {
		buf := append(pending[stream], b...)
		for {
			i := bytes.IndexAny(buf, "\r\n")
			if i < 0 {
				break
			}
			if onLine != nil && i > 0 {
				onLine(string(buf[:i]))
			}
			buf = buf[i+1:]
		}
		pending[stream] = append([]byte(nil), buf...)
	}
	hdr := make([]byte, 8)
	for {
		peek, err := br.Peek(1)
		if err != nil {
			break
		}
		if peek[0] > 2 {
			// 不是多工格式（例如 TTY 模式），直接當純文字讀
			rest, _ := io.ReadAll(br)
			emit(1, rest)
			break
		}
		if _, err := io.ReadFull(br, hdr); err != nil {
			break
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		stream := int(hdr[0])
		if stream > 2 {
			stream = 1
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			emit(stream, payload)
			break
		}
		emit(stream, payload)
	}
	for _, p := range pending {
		if len(p) > 0 && onLine != nil {
			onLine(string(p))
		}
	}
}
