//go:build !linux

package doctor

import (
	"errors"
	"os/exec"
)

func freeBytes(string) (int64, error) { return 0, errors.New("不支援此平台") }

func setDetach(*exec.Cmd) {}
