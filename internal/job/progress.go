package job

import (
	"regexp"
	"strconv"
	"strings"
)

// Marker 是腳本輸出的內部標記行（@@SR ...），不寫入 log。
const Marker = "@@SR "

var (
	// dnf / yum 交易：「  Installing  : gcc-8.5.0-10.el8.x86_64   28/45」
	reTxn = regexp.MustCompile(`^\s*(Installing|Upgrading|Updating|Downgrading|Reinstalling|Obsoleting|Erasing|Cleanup|Verifying|Running scriptlet)\s*:\s*(\S+).*?\s(\d+)\s*/\s*(\d+)\s*$`)
	// dnf 下載：「(3/45): gcc-8.5.0-10.el8.x86_64.rpm   12 MB/s | 23 MB  00:01」
	reDownload = regexp.MustCompile(`^\((\d+)/(\d+)\):\s*(\S+)`)
	// rpmbuild 階段：「Executing(%build): /bin/sh -e /var/tmp/rpm-tmp.xxx」
	reExec = regexp.MustCompile(`^Executing\((%\w+)\)`)
)

// PkgProgress 是解析 dnf/yum 輸出得到的進度。
type PkgProgress struct {
	Phase   string // download / install / verify
	Current int
	Total   int
	Package string
}

// ParsePkgLine 解析一行 dnf/yum 輸出。
func ParsePkgLine(line string) (PkgProgress, bool) {
	if m := reTxn.FindStringSubmatch(line); m != nil {
		cur, _ := strconv.Atoi(m[3])
		tot, _ := strconv.Atoi(m[4])
		phase := "install"
		switch m[1] {
		case "Verifying":
			phase = "verify"
		case "Running scriptlet", "Cleanup", "Erasing":
			phase = "scriptlet"
		}
		return PkgProgress{Phase: phase, Current: cur, Total: tot, Package: trimPkg(m[2])}, true
	}
	if m := reDownload.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
		cur, _ := strconv.Atoi(m[1])
		tot, _ := strconv.Atoi(m[2])
		return PkgProgress{Phase: "download", Current: cur, Total: tot, Package: trimPkg(m[3])}, true
	}
	return PkgProgress{}, false
}

func trimPkg(s string) string {
	s = strings.TrimSuffix(s, ".rpm")
	if i := strings.Index(s, ":"); i >= 0 && i < len(s)-1 && !strings.Contains(s[:i], "-") {
		// yum 有時會輸出 "1:openssl-1.0..."，去掉 epoch
		s = s[i+1:]
	}
	return s
}

// ParseRpmbuildPhase 從 rpmbuild 輸出判斷目前階段（%prep、%build、%install、%check、打包）。
func ParseRpmbuildPhase(line string) (string, bool) {
	if m := reExec.FindStringSubmatch(line); m != nil {
		return m[1], true
	}
	if strings.HasPrefix(line, "Processing files:") {
		return "打包", true
	}
	if strings.HasPrefix(line, "Wrote: ") {
		return "寫出 RPM", true
	}
	return "", false
}

// ParseMarker 解析 @@SR 標記，傳回指令與參數。
func ParseMarker(line string) (cmd string, args []string, ok bool) {
	if !strings.HasPrefix(line, Marker) {
		return "", nil, false
	}
	rest := strings.TrimPrefix(line, Marker)
	if strings.HasPrefix(rest, "dep\t") {
		return "dep", strings.Split(strings.TrimPrefix(rest, "dep\t"), "\t"), true
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", nil, false
	}
	return f[0], f[1:], true
}
