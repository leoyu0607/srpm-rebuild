// Package specedit 修改 spec 檔：放寬或移除 BuildRequires、加上 Release 後綴。
package specedit

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Action 是對一筆 BuildRequires 的處理方式。
type Action string

const (
	Relax   Action = "relax"   // 移除版本限制
	Remove  Action = "remove"  // 整筆移除
	UsrMove Action = "usrmove" // 把 /bin、/sbin、/lib 開頭的檔案路徑改為 /usr 底下（el8 起已合併）
)

// Valid 表示是否為可套用的動作。
func (a Action) Valid() bool { return a == Relax || a == Remove || a == UsrMove }

// UsrPath 傳回 /bin/x、/sbin/x、/lib/x、/lib64/x 對應的 /usr 路徑；不適用時傳回空字串。
func UsrPath(p string) string {
	for _, pre := range []string{"/bin/", "/sbin/", "/lib/", "/lib64/"} {
		if strings.HasPrefix(p, pre) {
			return "/usr" + p
		}
	}
	return ""
}

// Result 是修改結果。
type Result struct {
	Spec     string   // 修改後的 spec 內容
	Changes  []string // 人看得懂的變更說明
	NotFound []string // 在 spec 中找不到、無法修改的項目
}

var (
	reBR      = regexp.MustCompile(`(?i)^(\s*BuildRequires\s*:\s*)(.*)$`)
	reRelease = regexp.MustCompile(`(?i)^(\s*Release\s*:\s*)(\S.*?)\s*$`)
	reSuffix  = regexp.MustCompile(`^[A-Za-z0-9._+~^]+$`)
	reArch    = regexp.MustCompile(`\((x86-64|x86-32|aarch-64|armv7hl-32|ppc-64|s390-64)\)$`)
	ops       = map[string]bool{"<": true, "<=": true, "=": true, "==": true, ">=": true, ">": true}
)

// ValidSuffix 檢查 Release 後綴字元是否合法。
func ValidSuffix(s string) bool { return s == "" || reSuffix.MatchString(s) }

// Apply 套用變更。decisions 的 key 是分析結果中的相依名稱（已展開巨集）；
// macros 用來展開 spec 中常見的巨集（例如 name、version）以便比對。
func Apply(spec string, decisions map[string]Action, macros map[string]string, releaseSuffix string) (Result, error) {
	if !ValidSuffix(releaseSuffix) {
		return Result{}, fmt.Errorf("Release 後綴只能包含英數字與 . _ + ~ ^：%q", releaseSuffix)
	}
	want := map[string]Action{}
	for name, a := range decisions {
		if a.Valid() {
			want[normalize(name, nil)] = a
		}
	}
	found := map[string]bool{}
	var res Result

	lines := strings.Split(spec, "\n")
	out := make([]string, 0, len(lines)+8)
	releaseDone := releaseSuffix == ""
	for _, line := range lines {
		if !releaseDone {
			if m := reRelease.FindStringSubmatch(line); m != nil {
				nl := m[1] + m[2] + releaseSuffix
				out = append(out, nl)
				res.Changes = append(res.Changes, fmt.Sprintf("Release：%s → %s", m[2], m[2]+releaseSuffix))
				releaseDone = true
				continue
			}
		}
		m := reBR.FindStringSubmatch(line)
		if m == nil || len(want) == 0 {
			out = append(out, line)
			continue
		}
		deps := splitDeps(m[2])
		var kept []string
		changed := false
		for _, d := range deps {
			key := normalize(d.name, macros)
			a, hit := want[key]
			if !hit {
				kept = append(kept, d.String())
				continue
			}
			found[key] = true
			switch a {
			case Remove:
				changed = true
				res.Changes = append(res.Changes, "移除 BuildRequires："+d.String())
			case Relax:
				if d.op == "" {
					kept = append(kept, d.String())
					continue
				}
				changed = true
				res.Changes = append(res.Changes, fmt.Sprintf("放寬 BuildRequires：%s → %s", d.String(), d.name))
				kept = append(kept, d.name)
			case UsrMove:
				np := UsrPath(d.name)
				if np == "" {
					kept = append(kept, d.String())
					continue
				}
				changed = true
				nd := d
				nd.name = np
				res.Changes = append(res.Changes, fmt.Sprintf("改用 /usr 路徑：%s → %s", d.String(), nd.String()))
				kept = append(kept, nd.String())
			}
		}
		if !changed {
			out = append(out, line)
			continue
		}
		out = append(out, "# [srpm-rebuild] 原始："+strings.TrimSpace(line))
		if len(kept) > 0 {
			out = append(out, m[1]+strings.Join(kept, ", "))
		}
	}
	if !releaseDone {
		return Result{}, fmt.Errorf("spec 中找不到 Release 標籤，無法加上後綴")
	}
	for name := range decisions {
		if a := decisions[name]; a.Valid() && !found[normalize(name, nil)] {
			res.NotFound = append(res.NotFound, name)
		}
	}
	sort.Strings(res.NotFound)
	res.Spec = strings.Join(out, "\n")
	return res, nil
}

// normalize 讓 spec 原文與 rpmspec 展開後的名稱可以互相比對。
func normalize(name string, macros map[string]string) string {
	n := strings.TrimSpace(name)
	n = strings.ReplaceAll(n, "%{?_isa}", "")
	n = strings.ReplaceAll(n, "%{_isa}", "")
	for k, v := range macros {
		n = strings.ReplaceAll(n, "%{"+k+"}", v)
		n = strings.ReplaceAll(n, "%{?"+k+"}", v)
	}
	if v, ok := macros["name"]; ok {
		n = regexp.MustCompile(`%name\b`).ReplaceAllString(n, v)
	}
	n = reArch.ReplaceAllString(n, "")
	return n
}

type dep struct{ name, op, ver string }

func (d dep) String() string {
	if d.op == "" {
		return d.name
	}
	return d.name + " " + d.op + " " + d.ver
}

// splitDeps 把 BuildRequires 的值拆成多筆相依（以逗號或空白分隔，括號內的 rich dependency 視為一筆）。
func splitDeps(s string) []dep {
	var toks []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		switch {
		case r == '(' && cur.Len() == 0:
			depth++
			cur.WriteRune(r)
		case r == '(':
			depth++
			cur.WriteRune(r)
		case r == ')':
			depth--
			cur.WriteRune(r)
			if depth == 0 && strings.HasPrefix(cur.String(), "(") {
				flush()
			}
		case depth > 0:
			cur.WriteRune(r)
		case r == ',' || r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()

	// 拆開黏在一起的運算子，例如 foo>=1.0
	var t2 []string
	reGlued := regexp.MustCompile(`^([^<>=]+)(<=|>=|==|<|>|=)(.+)$`)
	for _, t := range toks {
		if !strings.HasPrefix(t, "(") && !strings.Contains(t, "%") {
			if m := reGlued.FindStringSubmatch(t); m != nil {
				t2 = append(t2, m[1], m[2], m[3])
				continue
			}
		}
		t2 = append(t2, t)
	}

	var deps []dep
	for i := 0; i < len(t2); i++ {
		d := dep{name: t2[i]}
		if i+2 < len(t2) && ops[t2[i+1]] {
			d.op, d.ver = t2[i+1], t2[i+2]
			i += 2
		}
		deps = append(deps, d)
	}
	return deps
}
