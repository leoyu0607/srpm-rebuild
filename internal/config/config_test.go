package config

import (
	"bufio"
	"strings"
	"testing"
)

func TestTemplateRoundTrip(t *testing.T) {
	c := Default()
	c.MaxParallel = 5
	c.DnfCache = true
	var got Config
	if err := Parse(bufio.NewScanner(strings.NewReader(Template(c))), &got); err != nil {
		t.Fatal(err)
	}
	if got.MaxParallel != 5 || !got.DnfCache || got.EPEL9URL != c.EPEL9URL || got.Listen != c.Listen {
		t.Fatalf("round trip 不一致：%+v", got)
	}
}

func TestParseErrors(t *testing.T) {
	var c Config
	if err := Parse(bufio.NewScanner(strings.NewReader("nope: 1")), &c); err == nil {
		t.Error("未知鍵應回報錯誤")
	}
	if err := Parse(bufio.NewScanner(strings.NewReader("cpus: abc")), &c); err == nil {
		t.Error("非整數應回報錯誤")
	}
	if err := Parse(bufio.NewScanner(strings.NewReader("cpus: 4 # 註解\ndnf_cache: yes")), &c); err != nil || c.CPUs != 4 || !c.DnfCache {
		t.Errorf("err=%v c=%+v", err, c)
	}
}
