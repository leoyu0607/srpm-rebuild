// Package rpm 提供純 Go 的 RPM 檔頭解析與版本比較（rpmvercmp），不依賴外部程式。
package rpm

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// RPM 標籤編號（只列出本專案用到的）。
const (
	TagName              = 1000
	TagVersion           = 1001
	TagRelease           = 1002
	TagEpoch             = 1003
	TagSummary           = 1004
	TagArch              = 1022
	TagOldFilenames      = 1027
	TagSourceRPM         = 1044
	TagProvideName       = 1047
	TagRequireFlags      = 1048
	TagRequireName       = 1049
	TagRequireVersion    = 1050
	TagSourcePackage     = 1106
	TagProvideFlags      = 1112
	TagProvideVersion    = 1113
	TagBasenames         = 1117
	TagPayloadFormat     = 1124
	TagPayloadCompressor = 1125
)

// 檔頭資料型別。
const (
	typeNull        = 0
	typeChar        = 1
	typeInt8        = 2
	typeInt16       = 3
	typeInt32       = 4
	typeInt64       = 5
	typeString      = 6
	typeBin         = 7
	typeStringArray = 8
	typeI18NString  = 9
)

// 相依旗標。
const (
	SenseLess    = 0x02
	SenseGreater = 0x04
	SenseEqual   = 0x08
	SenseRPMLib  = 0x01000000
)

var (
	leadMagic   = []byte{0xed, 0xab, 0xee, 0xdb}
	headerMagic = []byte{0x8e, 0xad, 0xe8, 0x01}

	// ErrNotRPM 表示檔案不是 RPM（lead magic 不符）。
	ErrNotRPM = errors.New("不是 RPM 檔案（檔頭 magic 不符）")
)

const (
	maxIndexEntries = 1 << 16
	maxStoreSize    = 256 << 20
)

// Dependency 代表一筆 Requires / Provides。
type Dependency struct {
	Name    string
	Flags   uint32
	Version string
}

// Op 傳回比較運算子（"", "<", "<=", "=", ">=", ">"）。
func (d Dependency) Op() string { return FlagsToOp(d.Flags) }

// FlagsToOp 把旗標轉為運算子字串。
func FlagsToOp(f uint32) string {
	switch f & (SenseLess | SenseGreater | SenseEqual) {
	case SenseLess:
		return "<"
	case SenseLess | SenseEqual:
		return "<="
	case SenseEqual:
		return "="
	case SenseGreater | SenseEqual:
		return ">="
	case SenseGreater:
		return ">"
	}
	return ""
}

// String 以 rpm 慣用格式輸出，例如 "openssl-devel >= 1:3.0"。
func (d Dependency) String() string {
	if op := d.Op(); op != "" && d.Version != "" {
		return d.Name + " " + op + " " + d.Version
	}
	return d.Name
}

// IsRPMLib 表示是否為 rpmlib(...) 內部相依。
func (d Dependency) IsRPMLib() bool {
	return d.Flags&SenseRPMLib != 0 || strings.HasPrefix(d.Name, "rpmlib(")
}

// Package 是解析後的 RPM 摘要資訊。
type Package struct {
	IsSource          bool
	Name              string
	Version           string
	Release           string
	Epoch             int
	HasEpoch          bool
	Arch              string
	Summary           string
	SourceRPM         string
	PayloadFormat     string
	PayloadCompressor string
	Requires          []Dependency
	Provides          []Dependency
	Files             []string // 檔名（basename）；SRPM 中即 spec 與原始碼檔
}

// NVR 傳回 name-version-release。
func (p *Package) NVR() string { return p.Name + "-" + p.Version + "-" + p.Release }

// EVR 傳回 [epoch:]version-release。
func (p *Package) EVR() string {
	if p.HasEpoch {
		return fmt.Sprintf("%d:%s-%s", p.Epoch, p.Version, p.Release)
	}
	return p.Version + "-" + p.Release
}

// SpecFile 傳回 SRPM 中的 spec 檔名（找不到時為空字串）。
func (p *Package) SpecFile() string {
	for _, f := range p.Files {
		if strings.HasSuffix(f, ".spec") {
			return f
		}
	}
	return ""
}

// BuildRequires 傳回去除 rpmlib() 後的相依；對 SRPM 而言即 BuildRequires。
func (p *Package) BuildRequires() []Dependency {
	var out []Dependency
	for _, d := range p.Requires {
		if !d.IsRPMLib() {
			out = append(out, d)
		}
	}
	return out
}

// ReadPackageFile 開檔並解析。
func ReadPackageFile(path string) (*Package, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadPackage(bufio.NewReader(f))
}

// ReadPackage 從 r 讀取 lead、簽章檔頭與主檔頭（不讀 payload）。
func ReadPackage(r io.Reader) (*Package, error) {
	lead := make([]byte, 96)
	if _, err := io.ReadFull(r, lead); err != nil {
		return nil, fmt.Errorf("讀取 lead 失敗：%w", err)
	}
	if string(lead[:4]) != string(leadMagic) {
		return nil, ErrNotRPM
	}
	if lead[4] < 3 {
		return nil, fmt.Errorf("不支援的 RPM 格式版本 %d", lead[4])
	}
	leadType := binary.BigEndian.Uint16(lead[6:8])

	if _, err := readHeader(r, true); err != nil {
		return nil, fmt.Errorf("簽章檔頭：%w", err)
	}
	h, err := readHeader(r, false)
	if err != nil {
		return nil, fmt.Errorf("主檔頭：%w", err)
	}

	p := &Package{
		Name:              h.String(TagName),
		Version:           h.String(TagVersion),
		Release:           h.String(TagRelease),
		Arch:              h.String(TagArch),
		Summary:           h.String(TagSummary),
		SourceRPM:         h.String(TagSourceRPM),
		PayloadFormat:     h.String(TagPayloadFormat),
		PayloadCompressor: h.String(TagPayloadCompressor),
	}
	if ep := h.Int32s(TagEpoch); len(ep) > 0 {
		p.Epoch, p.HasEpoch = int(ep[0]), true
	}
	// SRPM：lead type = 1，且沒有 SOURCERPM 標籤（或有 SOURCEPACKAGE）。
	_, hasSrcPkg := h.entries[TagSourcePackage]
	p.IsSource = leadType == 1 && (p.SourceRPM == "" || hasSrcPkg)
	if p.Name == "" || p.Version == "" {
		return nil, errors.New("檔頭缺少 Name/Version")
	}
	p.Requires = deps(h, TagRequireName, TagRequireFlags, TagRequireVersion)
	p.Provides = deps(h, TagProvideName, TagProvideFlags, TagProvideVersion)
	p.Files = h.Strings(TagBasenames)
	if len(p.Files) == 0 {
		for _, f := range h.Strings(TagOldFilenames) {
			if i := strings.LastIndexByte(f, '/'); i >= 0 {
				f = f[i+1:]
			}
			p.Files = append(p.Files, f)
		}
	}
	return p, nil
}

func deps(h *Header, nameTag, flagTag, verTag uint32) []Dependency {
	names := h.Strings(nameTag)
	flags := h.Int32s(flagTag)
	vers := h.Strings(verTag)
	out := make([]Dependency, 0, len(names))
	for i, n := range names {
		d := Dependency{Name: n}
		if i < len(flags) {
			d.Flags = uint32(flags[i])
		}
		if i < len(vers) {
			d.Version = vers[i]
		}
		out = append(out, d)
	}
	return out
}

type entry struct {
	typ   uint32
	count uint32
	data  []byte // 從 offset 起算到資料區結尾
}

// Header 是單一 RPM 檔頭結構。
type Header struct {
	entries map[uint32]entry
}

func readHeader(r io.Reader, pad bool) (*Header, error) {
	intro := make([]byte, 16)
	if _, err := io.ReadFull(r, intro); err != nil {
		return nil, err
	}
	if string(intro[:4]) != string(headerMagic) {
		return nil, errors.New("檔頭 magic 不符")
	}
	nindex := binary.BigEndian.Uint32(intro[8:12])
	hsize := binary.BigEndian.Uint32(intro[12:16])
	if nindex > maxIndexEntries || hsize > maxStoreSize {
		return nil, fmt.Errorf("檔頭大小異常（index=%d, data=%d）", nindex, hsize)
	}
	index := make([]byte, 16*int(nindex))
	if _, err := io.ReadFull(r, index); err != nil {
		return nil, err
	}
	store := make([]byte, hsize)
	if _, err := io.ReadFull(r, store); err != nil {
		return nil, err
	}
	if pad {
		if p := (8 - hsize%8) % 8; p > 0 {
			if _, err := io.CopyN(io.Discard, r, int64(p)); err != nil {
				return nil, err
			}
		}
	}
	h := &Header{entries: make(map[uint32]entry, nindex)}
	for i := 0; i < int(nindex); i++ {
		e := index[i*16 : i*16+16]
		tag := binary.BigEndian.Uint32(e[0:4])
		typ := binary.BigEndian.Uint32(e[4:8])
		off := binary.BigEndian.Uint32(e[8:12])
		cnt := binary.BigEndian.Uint32(e[12:16])
		if off > hsize || typ > typeI18NString {
			return nil, fmt.Errorf("標籤 %d 的位移或型別不合法", tag)
		}
		h.entries[tag] = entry{typ: typ, count: cnt, data: store[off:]}
	}
	return h, nil
}

// String 讀取字串標籤（STRING_ARRAY / I18N 取第一個）。
func (h *Header) String(tag uint32) string {
	s := h.Strings(tag)
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// Strings 讀取字串陣列標籤。
func (h *Header) Strings(tag uint32) []string {
	e, ok := h.entries[tag]
	if !ok {
		return nil
	}
	n := int(e.count)
	if e.typ == typeString {
		n = 1
	} else if e.typ != typeStringArray && e.typ != typeI18NString {
		return nil
	}
	if n > len(e.data) {
		return nil
	}
	out := make([]string, 0, n)
	b := e.data
	for i := 0; i < n; i++ {
		j := 0
		for j < len(b) && b[j] != 0 {
			j++
		}
		if j >= len(b) {
			break
		}
		out = append(out, string(b[:j]))
		b = b[j+1:]
	}
	return out
}

// Int32s 讀取整數標籤（INT8/16/32 皆轉為 int32）。
func (h *Header) Int32s(tag uint32) []int32 {
	e, ok := h.entries[tag]
	if !ok {
		return nil
	}
	var size int
	switch e.typ {
	case typeChar, typeInt8:
		size = 1
	case typeInt16:
		size = 2
	case typeInt32:
		size = 4
	default:
		return nil
	}
	n := int(e.count)
	if n*size > len(e.data) {
		return nil
	}
	out := make([]int32, n)
	for i := 0; i < n; i++ {
		b := e.data[i*size:]
		switch size {
		case 1:
			out[i] = int32(b[0])
		case 2:
			out[i] = int32(binary.BigEndian.Uint16(b))
		case 4:
			out[i] = int32(binary.BigEndian.Uint32(b))
		}
	}
	return out
}
