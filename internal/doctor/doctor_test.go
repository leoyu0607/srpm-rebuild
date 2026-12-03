package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeSys struct {
	goos    string
	env     map[string]string
	files   map[string]string
	exists  map[string]bool
	paths   map[string]bool
	uid     int
	user    string
	podVer  string
	started []string
	sockets map[string]string // socket → kind
	sockErr map[string]error
	runErr  error
}

func (f *fakeSys) GOOS() string                                    { return nonEmpty(f.goos, "linux") }
func (f *fakeSys) Getenv(k string) string                          { return f.env[k] }
func (f *fakeSys) UID() int                                        { return f.uid }
func (f *fakeSys) Username() string                                { return f.user }
func (f *fakeSys) Exists(p string) bool                            { _, ok := f.files[p]; return ok || f.exists[p] }
func (f *fakeSys) EngineRoot(context.Context, string) string       { return "" }
func (f *fakeSys) FreeBytes(string) (int64, error)                 { return 100 << 30, nil }
func (f *fakeSys) HTTPStatus(context.Context, string) (int, error) { return 200, nil }
func (f *fakeSys) ReadFile(p string) ([]byte, error) {
	if s, ok := f.files[p]; ok {
		return []byte(s), nil
	}
	return nil, errors.New("no such file")
}
func (f *fakeSys) LookPath(n string) (string, error) {
	if f.paths[n] {
		return "/usr/bin/" + n, nil
	}
	return "", errors.New("not found")
}
func (f *fakeSys) Output(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name == "podman" && f.podVer != "" {
		return []byte(`{"Client":{"Version":"` + f.podVer + `"}}`), nil
	}
	return nil, errors.New("fail")
}
func (f *fakeSys) StartPodmanService(_ context.Context, sock string) error {
	f.started = append(f.started, sock)
	f.exists[sock] = true
	f.sockets[sock] = "podman"
	return nil
}
func (f *fakeSys) PingSocket(_ context.Context, sock string) (string, string, error) {
	if err := f.sockErr[sock]; err != nil {
		return "", "", err
	}
	if k, ok := f.sockets[sock]; ok {
		return k, "4.9.4", nil
	}
	return "", "", errors.New("connection refused")
}
func (f *fakeSys) RunTestContainer(context.Context, string, string) error { return f.runErr }

func newFake(osRelease string) *fakeSys {
	return &fakeSys{
		env:     map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"},
		files:   map[string]string{"/etc/os-release": osRelease},
		exists:  map[string]bool{"/run/systemd/system": true},
		paths:   map[string]bool{},
		uid:     1000,
		user:    "leo",
		sockets: map[string]string{},
		sockErr: map[string]error{},
	}
}

const rocky9 = "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.4\"\nPRETTY_NAME=\"Rocky Linux 9.4\"\n"
const ubuntu22 = "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"22.04\"\nPRETTY_NAME=\"Ubuntu 22.04.4 LTS\"\n"

func find(r *Result, title string) Check {
	for _, c := range r.Checks {
		if strings.Contains(c.Title, title) {
			return c
		}
	}
	return Check{}
}

func TestNoPodman(t *testing.T) {
	f := newFake(rocky9)
	r := Run(context.Background(), f, Options{SkipNetwork: true})
	c := find(r, "podman 安裝")
	if c.Status != Fail || len(c.Fix) == 0 || c.Fix[0] != "sudo dnf install -y podman" {
		t.Fatalf("Rocky 沒有 podman 應建議 dnf 安裝：%+v", c)
	}
	if r.Ready {
		t.Error("沒有容器引擎時不應 Ready")
	}
	// Ubuntu 22.04 應給 apt 指令
	u := Run(context.Background(), newFake(ubuntu22), Options{SkipNetwork: true})
	if fx := find(u, "podman 安裝").Fix; len(fx) == 0 || !strings.Contains(fx[0], "apt install -y podman uidmap slirp4netns") {
		t.Fatalf("Ubuntu 指令錯誤：%v", fx)
	}
	// CentOS 7 主機應建議 Docker CE
	c7 := Run(context.Background(), newFake("ID=\"centos\"\nVERSION_ID=\"7\"\n"), Options{SkipNetwork: true})
	if fx := strings.Join(find(c7, "podman 安裝").Fix, "\n"); !strings.Contains(fx, "docker-ce") {
		t.Fatalf("CentOS 7 應建議 Docker CE：%s", fx)
	}
	// Ubuntu 20.04 應建議升級
	u20 := Run(context.Background(), newFake("ID=ubuntu\nVERSION_ID=\"20.04\"\n"), Options{SkipNetwork: true})
	if n := strings.Join(find(u20, "podman 安裝").Notes, ""); !strings.Contains(n, "升級") {
		t.Fatalf("Ubuntu 20.04 應建議升級：%s", n)
	}
}

func TestPodmanWithoutSubuid(t *testing.T) {
	f := newFake(ubuntu22)
	f.paths["podman"] = true
	f.podVer = "4.6.2"
	f.files["/etc/subuid"] = "other:100000:65536\n"
	f.files["/etc/subgid"] = "other:100000:65536\n"
	f.exists["/run/user/1000/podman/podman.sock"] = true
	f.sockets["/run/user/1000/podman/podman.sock"] = "podman"
	f.runErr = errors.New("cannot find newuidmap: no subuid ranges found for user leo")
	r := Run(context.Background(), f, Options{SkipNetwork: true})
	c := find(r, "rootless")
	if c.Status != Fail || !strings.Contains(strings.Join(c.Fix, ""), "usermod --add-subuids") {
		t.Fatalf("缺 subuid 應建議 usermod：%+v", c)
	}
	if !strings.Contains(strings.Join(c.Fix, ""), "apt install -y uidmap") {
		t.Fatalf("缺 newuidmap 應建議安裝 uidmap：%+v", c)
	}
	if r.Ready {
		t.Error("測試容器失敗時不應 Ready")
	}
	if len(r.Fixes()) == 0 {
		t.Error("Fixes() 應有指令")
	}
}

func TestWSLWithoutSystemd(t *testing.T) {
	f := newFake(ubuntu22)
	delete(f.exists, "/run/systemd/system")
	delete(f.env, "XDG_RUNTIME_DIR")
	f.env["WSL_DISTRO_NAME"] = "Ubuntu-22.04"
	f.paths["podman"] = true
	f.paths["newuidmap"] = true
	f.podVer = "4.9.3"
	f.files["/etc/subuid"] = "leo:100000:65536\n"
	f.files["/etc/subgid"] = "leo:100000:65536\n"
	r := Run(context.Background(), f, Options{SkipNetwork: true})
	env := find(r, "所在環境")
	if !r.Env.WSL || r.Env.Systemd || !strings.Contains(env.Detail, "WSL2") {
		t.Fatalf("環境偵測錯誤：%+v", env)
	}
	if !strings.Contains(strings.Join(env.Notes, ""), "systemd=true") {
		t.Errorf("應提示 wsl.conf systemd 選配：%v", env.Notes)
	}
	if len(f.started) != 1 || f.started[0] != "/tmp/podman-run-1000/podman/podman.sock" {
		t.Fatalf("應自行啟動 podman service：%v", f.started)
	}
	sock := find(r, "API socket")
	if sock.Status != OK || !strings.Contains(sock.Detail, "已由本服務啟動") {
		t.Fatalf("socket 檢查：%+v", sock)
	}
	if !r.Ready || r.Engine != "podman" {
		t.Fatalf("應可使用：%+v", r)
	}
	// 選配的 wsl 指令不應出現在 --fix 會執行的清單裡
	if len(r.Fixes()) != 0 {
		t.Errorf("Fixes() = %v", r.Fixes())
	}
}

func TestDockerFallback(t *testing.T) {
	f := newFake(ubuntu22)
	f.exists["/var/run/docker.sock"] = true
	f.sockErr["/var/run/docker.sock"] = errors.New("dial unix /var/run/docker.sock: connect: permission denied")
	r := Run(context.Background(), f, Options{SkipNetwork: true})
	if c := find(r, "docker"); c.Status != Fail || c.Fix[0] != "sudo usermod -aG docker $USER" {
		t.Fatalf("docker 權限：%+v", c)
	}
	delete(f.sockErr, "/var/run/docker.sock")
	f.sockets["/var/run/docker.sock"] = "docker"
	r = Run(context.Background(), f, Options{SkipNetwork: true})
	if !r.Ready || r.Engine != "docker" {
		t.Fatalf("應改用 docker：%+v", r)
	}
	if c := find(r, "podman 安裝"); c.Status != Warn {
		t.Errorf("有 docker 時 podman 缺少應降為警告：%+v", c)
	}
}

func TestNotLinux(t *testing.T) {
	f := newFake("")
	f.goos = "windows"
	if r := Run(context.Background(), f, Options{}); r.Ready || r.Checks[0].Status != Fail {
		t.Fatal("非 Linux 應失敗")
	}
}
