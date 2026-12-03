package rpm

import (
	"bytes"
	"testing"
)

func TestVercmp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0},
		{"1.0", "2.0", -1},
		{"2.0", "1.0", 1},
		{"2.0.1", "2.0", 1},
		{"1.1.1k", "3.0", -1},
		{"1.1.1k", "1.1.1j", 1},
		{"10", "9", 1},
		{"010", "10", 0},
		{"1.0a", "1.0", 1},
		{"1.0", "1.0a", -1},
		{"a", "1", -1},
		{"1", "a", 1},
		{"1.0~rc1", "1.0", -1},
		{"1.0~rc1", "1.0~rc2", -1},
		{"1.0^git1", "1.0", 1},
		{"1.0^git1", "1.0.1", -1},
		{"1.0^", "1.0", 1},
		{"8.0p1", "9.9p1", -1},
		{"1.0.0", "1_0_0", 0},
		{"5.5p1", "5.10p1", -1},
	}
	for _, c := range cases {
		if got := Vercmp(c.a, c.b); got != c.want {
			t.Errorf("Vercmp(%q,%q)=%d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestSatisfies(t *testing.T) {
	have := ParseEVR("1:1.1.1k-7.el8_6")
	if Satisfies(have, ">=", ParseEVR("1:3.0")) {
		t.Error("1.1.1k 不應滿足 >= 3.0")
	}
	if !Satisfies(have, ">=", ParseEVR("1:1.1.1")) {
		t.Error("1.1.1k 應滿足 >= 1.1.1")
	}
	if Satisfies(ParseEVR("3.0.7-1"), ">=", ParseEVR("1:1.0")) {
		t.Error("epoch 0 不應滿足 epoch 1 的限制")
	}
	if !Satisfies(ParseEVR("1.0-5"), "=", ParseEVR("1.0")) {
		t.Error("沒有 release 的限制應忽略 release")
	}
}

func TestParseDep(t *testing.T) {
	n, op, v := ParseDep("openssl-devel >= 1:3.0")
	if n != "openssl-devel" || op != ">=" || v != "1:3.0" {
		t.Errorf("got %q %q %q", n, op, v)
	}
	n, op, _ = ParseDep("(foo or bar)")
	if n != "(foo or bar)" || op != "" {
		t.Errorf("rich dep: %q %q", n, op)
	}
}

func TestReadWriteMinimal(t *testing.T) {
	var buf bytes.Buffer
	err := WriteMinimal(&buf, MinimalSpec{
		Source: true, Name: "openssh", Version: "9.9p1", Release: "1.el9", Arch: "x86_64",
		Requires: []Dependency{
			{Name: "rpmlib(CompressedFileNames)", Flags: SenseLess | SenseEqual | SenseRPMLib, Version: "3.0.4-1"},
			{Name: "openssl-devel", Flags: SenseGreater | SenseEqual, Version: "1:3.0"},
			{Name: "zlib-devel"},
		},
		Files: []string{"openssh-9.9p1.tar.gz", "openssh.spec"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := ReadPackage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !p.IsSource || p.NVR() != "openssh-9.9p1-1.el9" {
		t.Fatalf("解析結果錯誤：%+v", p)
	}
	br := p.BuildRequires()
	if len(br) != 2 || br[0].String() != "openssl-devel >= 1:3.0" || br[1].String() != "zlib-devel" {
		t.Fatalf("BuildRequires = %v", br)
	}
	if p.SpecFile() != "openssh.spec" {
		t.Fatalf("SpecFile = %q", p.SpecFile())
	}
}

func TestBinaryNotSource(t *testing.T) {
	var buf bytes.Buffer
	WriteMinimal(&buf, MinimalSpec{Name: "zlib", Version: "1.2", Release: "1", Arch: "x86_64"})
	p, err := ReadPackage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if p.IsSource {
		t.Fatal("二進位 RPM 被判為 SRPM")
	}
}

func TestRejectGarbage(t *testing.T) {
	if _, err := ReadPackage(bytes.NewReader(make([]byte, 200))); err != ErrNotRPM {
		t.Fatalf("err = %v", err)
	}
	// lead 正確但檔頭損毀
	b := make([]byte, 200)
	copy(b, leadMagic)
	b[4] = 3
	if _, err := ReadPackage(bytes.NewReader(b)); err == nil {
		t.Fatal("應回報錯誤")
	}
}
