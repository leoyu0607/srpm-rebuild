package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/leoyu0607/srpm-rebuild/internal/engine"
)

// RealSystem 是實際主機的 System 實作。它會記住自己啟動的 podman 子行程，Close 時結束。
type RealSystem struct {
	osSystem
	mu      sync.Mutex
	service *exec.Cmd
	done    chan struct{}
}

// NewRealSystem 建立實際主機的 System。
func NewRealSystem() *RealSystem { return &RealSystem{} }

func (*RealSystem) GOOS() string { return runtime.GOOS }

func (*RealSystem) LookPath(n string) (string, error) { return exec.LookPath(n) }

func (*RealSystem) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func (*RealSystem) UID() int { return os.Getuid() }

func (*RealSystem) Username() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

// StartPodmanService 啟動 `podman system service --time=0`，等待 socket 可以連線（最多 15 秒）。
func (s *RealSystem) StartPodmanService(ctx context.Context, socket string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := false
	if s.done != nil {
		select {
		case <-s.done:
		default:
			running = true
		}
	}
	if !running {
		if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
			return err
		}
		_ = os.Remove(socket) // 清掉連不上的舊 socket 檔
		cmd := exec.Command("podman", "system", "service", "--time=0", "unix://"+socket)
		setDetach(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		done := make(chan struct{})
		s.service, s.done = cmd, done
		go func() { cmd.Wait(); close(done) }()
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := s.PingSocket(ctx, socket); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errors.New("podman system service 啟動後立即結束")
		case <-time.After(300 * time.Millisecond):
		}
	}
	return errors.New("等待 socket 逾時")
}

// Close 結束由本服務啟動的 podman 子行程（先 SIGTERM 讓它清掉 socket 檔，2 秒後仍未結束才強制終止）。
func (s *RealSystem) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.service == nil || s.done == nil {
		return
	}
	select {
	case <-s.done:
		return
	default:
	}
	_ = s.service.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		_ = s.service.Process.Kill()
	}
}

func (*RealSystem) PingSocket(ctx context.Context, socket string) (string, string, error) {
	c := engine.New(socket)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v, err := c.Version(ctx)
	if err != nil {
		return "", "", err
	}
	return c.Kind, v.Version, nil
}

func (*RealSystem) RunTestContainer(ctx context.Context, socket, image string) error {
	c := engine.New(socket)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if _, err := c.ImageInspect(ctx, image); err != nil {
		if !errors.Is(err, engine.ErrNotFound) {
			return err
		}
		if err := c.Pull(ctx, image, "", nil); err != nil {
			return fmt.Errorf("下載 %s 失敗：%w", image, err)
		}
	}
	var last string
	code, _, err := c.Run(ctx, engine.RunSpec{Image: image, Cmd: []string{"true"}}, func(l string) { last = l })
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("結束碼 %d：%s", code, last)
	}
	return nil
}

func (*RealSystem) HTTPStatus(ctx context.Context, url string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func (*RealSystem) FreeBytes(p string) (int64, error) { return freeBytes(p) }

func (*RealSystem) EngineRoot(ctx context.Context, socket string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := engine.New(socket).Info(ctx)
	if err != nil {
		return ""
	}
	return info.DockerRootDir
}
