package job

import (
	"fmt"
	"strings"
)

// shq 以單引號包住字串，安全地放進 shell 指令。
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }

// rpmDefines 把 define / with / without 轉成 --define 參數（rpmspec、builddep、rpmbuild 共用）。
func rpmDefines(o Options) string {
	var parts []string
	for _, d := range o.Defines {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		parts = append(parts, "--define "+shq(d))
	}
	for _, w := range o.With {
		if w = strings.TrimSpace(w); w != "" {
			parts = append(parts, "--define "+shq("_with_"+w+" --with-"+w))
		}
	}
	for _, w := range o.Without {
		if w = strings.TrimSpace(w); w != "" {
			parts = append(parts, "--define "+shq("_without_"+w+" --without-"+w))
		}
	}
	return strings.Join(parts, " ")
}

type scriptCtx struct {
	PM       string // dnf / yum
	SRPM     string // input 目錄下的檔名
	Spec     string // SPECS 下的檔名
	Opts     Options
	HasExtra bool
}

func (c scriptCtx) prelude() string {
	epel := ""
	if c.Opts.EPEL {
		epel = "--enablerepo=epel"
	}
	var br []string
	for _, x := range c.Opts.ExtraBuildRequires {
		br = append(br, shq(x))
	}
	return fmt.Sprintf(`set -o pipefail
export LC_ALL=C
TOP=/work/rpmbuild
SRPM=/work/input/%s
EPEL=%s
DEFS=(%s)
EXTRABR=(%s)
fixperm() { chmod -R a+rwX /work 2>/dev/null || true; }
trap fixperm EXIT
`, shq(c.SRPM), shq(epel), rpmDefines(c.Opts), strings.Join(br, " "))
}

// analysisScript 解開 SRPM、取得（以目標環境巨集展開的）BuildRequires，並逐一以 repoquery 比對。
func analysisScript(c scriptCtx) string {
	rq := `rq() { dnf -q repoquery $EPEL --qf '%{name}-%{evr}' --whatprovides "$1" 2>/dev/null | grep -v '^$' | sort -V; }`
	makecache := `dnf -q makecache $EPEL >/dev/null 2>&1 || true`
	if c.PM == "yum" {
		rq = `rq() { repoquery -q $EPEL --qf '%{name}-%{version}-%{release}' --whatprovides "$1" 2>/dev/null | grep -v '^$' | sort -V; }`
		makecache = `yum -q makecache $EPEL >/dev/null 2>&1 || true`
	}
	return c.prelude() + `
echo "@@SR step extract"
rm -rf "$TOP"
mkdir -p "$TOP"/{BUILD,BUILDROOT,RPMS,SOURCES,SPECS,SRPMS}
if ! rpm -i --nosignature --define "_topdir $TOP" "$SRPM"; then
  echo "@@SR fail extract"
  exit 1
fi
SPEC=$(ls "$TOP"/SPECS/*.spec 2>/dev/null | head -n1)
if [ -z "$SPEC" ]; then
  echo "@@SR fail nospec"
  exit 1
fi
echo "@@SR spec $(basename "$SPEC")"
echo "@@SR step buildrequires"
if ! rpmspec -q --buildrequires "${DEFS[@]}" "$SPEC" > /tmp/br.txt 2>/tmp/br.err; then
  cat /tmp/br.err
  echo "@@SR note rpmspec"
  rpm -qp --nosignature --requires "$SRPM" > /tmp/br.txt
fi
# 額外 BuildRequires 一併比對
for x in "${EXTRABR[@]}"; do echo "$x" >> /tmp/br.txt; done
grep -v '^rpmlib(' /tmp/br.txt | sed 's/[[:space:]]*$//' | grep -v '^$' | sort -u > /tmp/br2.txt
echo "@@SR step repoquery"
` + makecache + `
` + rq + `
total=$(wc -l < /tmp/br2.txt)
n=0
while IFS= read -r req; do
  n=$((n+1))
  echo "@@SR progress $n $total"
  case "$req" in
    "("*) printf '@@SR dep\t%s\t%s\t%s\n' "$req" rich ""; continue ;;
  esac
  name=${req%% *}
  latest=$(rq "$name" | tail -n1)
  if [ -z "$latest" ]; then
    st=missing
    # el8 起 /bin、/sbin、/lib 已併入 /usr：舊路徑找不到時檢查 /usr 底下的同名檔案
    case "$name" in
      /bin/*|/sbin/*|/lib/*|/lib64/*)
        alt=$(rq "/usr$name" | tail -n1)
        if [ -n "$alt" ]; then st=usrmove; latest=$alt; fi ;;
    esac
  elif [ "$name" = "$req" ]; then
    st=ok
  elif [ -n "$(rq "$req" | head -n1)" ]; then
    st=ok
  else
    st=version
  fi
  printf '@@SR dep\t%s\t%s\t%s\n' "$req" "$st" "$latest"
done < /tmp/br2.txt
echo "@@SR ok"
`
}

// buildScript 安裝額外 RPM 與 BuildRequires，接著執行 rpmbuild -ba，把產物複製到 /work/out。
func buildScript(c scriptCtx) string {
	extra := ""
	if c.HasExtra {
		extra = `echo "==> 安裝額外上傳的相依 RPM"
if ! ` + c.PM + ` -y install $EPEL /work/extra/*.rpm; then
  echo "@@SR fail extra"
  exit 1
fi
`
	}
	if len(c.Opts.ExtraBuildRequires) > 0 {
		extra += `echo "==> 安裝額外 BuildRequires：${EXTRABR[*]}"
if ! ` + c.PM + ` -y install $EPEL "${EXTRABR[@]}"; then
  echo "@@SR fail extrabr"
  exit 1
fi
`
	}
	builddep := `dnf -y builddep $EPEL "${DEFS[@]}" "$SPEC"`
	if c.PM == "yum" {
		builddep = `yum-builddep -y $EPEL "$SPEC"`
	}
	nocheck := ""
	if c.Opts.NoCheck {
		nocheck = "--nocheck"
	}
	return c.prelude() + `
SPEC="$TOP/SPECS/"` + shq(c.Spec) + `
rm -rf /work/out "$TOP"/RPMS/* "$TOP"/SRPMS/* "$TOP"/BUILDROOT/*
mkdir -p /work/out
echo "@@SR step deps"
` + extra + `if ! ` + builddep + `; then
  echo "@@SR fail deps"
  exit 1
fi
echo "@@SR step rpmbuild"
rpmbuild -ba --define "_topdir $TOP" ` + nocheck + ` "${DEFS[@]}" "$SPEC"
rc=$?
find "$TOP/RPMS" "$TOP/SRPMS" -name '*.rpm' -exec cp -f {} /work/out/ \;
if [ $rc -ne 0 ]; then
  echo "@@SR fail rpmbuild"
  exit $rc
fi
echo "@@SR ok"
`
}

// verifyScript 在乾淨的目標容器中以 --assumeno 試裝產出的 RPM，檢查相依是否解得開。
func verifyScript(c scriptCtx) string {
	extra := ""
	if c.HasExtra {
		extra = "/work/extra/*.rpm"
	}
	return c.prelude() + `
cd /work/out || exit 1
PKGS=$(ls *.rpm 2>/dev/null | grep -v '\.src\.rpm$' | grep -v -e '-debuginfo-' -e '-debugsource-' | sed 's#^#./#')
if [ -z "$PKGS" ]; then
  echo "@@SR verify nopkg"
  exit 0
fi
echo "@@SR step verify"
echo "==> 試裝：" $PKGS
` + c.PM + ` install --assumeno $EPEL $PKGS ` + extra + ` > /tmp/verify.log 2>&1
cat /tmp/verify.log
if grep -qE 'Operation aborted|Exiting on user command|Nothing to do' /tmp/verify.log; then
  echo "@@SR verify ok"
else
  echo "@@SR verify fail"
fi
`
}
