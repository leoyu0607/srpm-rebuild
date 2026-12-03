package specedit

import (
	"strings"
	"testing"
)

const spec = `Name: openssh
Version: 9.9p1
Release: 1%{?dist}
BuildRequires: openssl-devel%{?_isa} >= 1:3.0, zlib-devel
BuildRequires: pam-devel
BuildRequires:  libfido2-devel >= 1.5, (systemd-devel or systemd-libs)
BuildRequires: %{name}-common >= %{version}
BuildRequires: libedit-devel>=3.1
%description
BuildRequires: in description should still match only real tags
`

func TestRelaxAndRemove(t *testing.T) {
	res, err := Apply(spec, map[string]Action{
		"openssl-devel(x86-64)": Relax,
		"pam-devel":             Remove,
		"libfido2-devel":        Remove,
		"openssh-common":        Relax,
		"libedit-devel":         Relax,
		"does-not-exist":        Relax,
	}, map[string]string{"name": "openssh", "version": "9.9p1"}, ".el8.ai3")
	if err != nil {
		t.Fatal(err)
	}
	s := res.Spec
	for _, want := range []string{
		"Release: 1%{?dist}.el8.ai3",
		"BuildRequires: openssl-devel%{?_isa}, zlib-devel",
		"# [srpm-rebuild] 原始：BuildRequires: pam-devel",
		"BuildRequires:  (systemd-devel or systemd-libs)",
		"BuildRequires: %{name}-common\n",
		"BuildRequires: libedit-devel\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("缺少 %q\n---\n%s", want, s)
		}
	}
	if strings.Contains(s, "\nBuildRequires: pam-devel") {
		t.Error("pam-devel 應被移除")
	}
	if strings.Contains(s, ">= 1:3.0\n") || strings.Contains(s, "libfido2-devel >= 1.5\n") && !strings.Contains(s, "原始：BuildRequires:  libfido2") {
		t.Error("版本限制未移除")
	}
	if len(res.NotFound) != 1 || res.NotFound[0] != "does-not-exist" {
		t.Errorf("NotFound = %v", res.NotFound)
	}
	if len(res.Changes) < 6 {
		t.Errorf("Changes = %v", res.Changes)
	}
}

func TestNoChanges(t *testing.T) {
	res, err := Apply(spec, nil, nil, "")
	if err != nil || res.Spec != spec {
		t.Fatalf("沒有變更時內容應相同：%v", err)
	}
}

func TestBadSuffix(t *testing.T) {
	if _, err := Apply(spec, nil, nil, "; rm -rf /"); err == nil {
		t.Fatal("不合法的後綴應拒絕")
	}
	if _, err := Apply("Name: x\n", nil, nil, ".x"); err == nil {
		t.Fatal("沒有 Release 應回報錯誤")
	}
}

func TestSplitDeps(t *testing.T) {
	d := splitDeps("a >= 1, b,c  (d if e) f<2")
	got := []string{}
	for _, x := range d {
		got = append(got, x.String())
	}
	if strings.Join(got, "|") != "a >= 1|b|c|(d if e)|f < 2" {
		t.Fatalf("got %v", got)
	}
}

func TestUsrMove(t *testing.T) {
	res, err := Apply("Release: 1\nBuildRequires: /bin/login, perl\nBuildRequires: /sbin/ldconfig\n",
		map[string]Action{"/bin/login": UsrMove, "/sbin/ldconfig": UsrMove}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Spec, "BuildRequires: /usr/bin/login, perl") || !strings.Contains(res.Spec, "BuildRequires: /usr/sbin/ldconfig") {
		t.Fatalf("spec：\n%s", res.Spec)
	}
	if UsrPath("/usr/bin/x") != "" || UsrPath("login") != "" || UsrPath("/lib64/libc.so.6") != "/usr/lib64/libc.so.6" {
		t.Error("UsrPath 錯誤")
	}
}
