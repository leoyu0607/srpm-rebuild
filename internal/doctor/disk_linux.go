//go:build linux

package doctor

import (
	"os/exec"
	"syscall"
)

func freeBytes(p string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// setDetach 讓 podman 子行程有自己的 process group，Ctrl-C 不會直接打斷它，由 Close 統一結束。
func setDetach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
