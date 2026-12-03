package rpm

import (
	"bytes"
	"encoding/binary"
	"io"
	"sort"
)

// MinimalSpec 描述要產生的最小 RPM（只有 lead 與檔頭，沒有 payload）。
// 主要給測試使用，用來模擬上傳的 SRPM。
type MinimalSpec struct {
	Source   bool
	Name     string
	Version  string
	Release  string
	Arch     string
	Requires []Dependency
	Files    []string
}

// WriteMinimal 寫出一個可被 ReadPackage 解析的 RPM 檔頭。
func WriteMinimal(w io.Writer, s MinimalSpec) error {
	lead := make([]byte, 96)
	copy(lead, leadMagic)
	lead[4], lead[5] = 3, 0
	if s.Source {
		binary.BigEndian.PutUint16(lead[6:], 1)
	}
	copy(lead[10:75], s.Name+"-"+s.Version+"-"+s.Release)
	binary.BigEndian.PutUint16(lead[78:], 5) // signature type: header-style
	if _, err := w.Write(lead); err != nil {
		return err
	}
	// 空的簽章檔頭
	if _, err := w.Write(buildHeader(nil, true)); err != nil {
		return err
	}
	tags := map[uint32]any{
		TagName:    s.Name,
		TagVersion: s.Version,
		TagRelease: s.Release,
		TagArch:    s.Arch,
	}
	if s.Source {
		tags[TagSourcePackage] = []int32{1}
	} else {
		tags[TagSourceRPM] = s.Name + "-" + s.Version + "-" + s.Release + ".src.rpm"
	}
	if len(s.Requires) > 0 {
		var names, vers []string
		var flags []int32
		for _, d := range s.Requires {
			names = append(names, d.Name)
			vers = append(vers, d.Version)
			flags = append(flags, int32(d.Flags))
		}
		tags[TagRequireName] = names
		tags[TagRequireVersion] = vers
		tags[TagRequireFlags] = flags
	}
	if len(s.Files) > 0 {
		tags[TagBasenames] = s.Files
	}
	_, err := w.Write(buildHeader(tags, false))
	return err
}

func buildHeader(tags map[uint32]any, pad bool) []byte {
	keys := make([]uint32, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var index, store bytes.Buffer
	for _, k := range keys {
		var typ, cnt uint32
		switch v := tags[k].(type) {
		case string:
			typ, cnt = typeString, 1
			writeIdx(&index, k, typ, uint32(store.Len()), cnt)
			store.WriteString(v)
			store.WriteByte(0)
		case []string:
			typ, cnt = typeStringArray, uint32(len(v))
			writeIdx(&index, k, typ, uint32(store.Len()), cnt)
			for _, s := range v {
				store.WriteString(s)
				store.WriteByte(0)
			}
		case []int32:
			for store.Len()%4 != 0 {
				store.WriteByte(0)
			}
			typ, cnt = typeInt32, uint32(len(v))
			writeIdx(&index, k, typ, uint32(store.Len()), cnt)
			for _, n := range v {
				binary.Write(&store, binary.BigEndian, n)
			}
		}
	}
	var out bytes.Buffer
	out.Write(headerMagic)
	out.Write([]byte{0, 0, 0, 0})
	binary.Write(&out, binary.BigEndian, uint32(len(keys)))
	binary.Write(&out, binary.BigEndian, uint32(store.Len()))
	out.Write(index.Bytes())
	out.Write(store.Bytes())
	if pad {
		for out.Len()%8 != 0 {
			out.WriteByte(0)
		}
	}
	return out.Bytes()
}

func writeIdx(b *bytes.Buffer, tag, typ, off, cnt uint32) {
	binary.Write(b, binary.BigEndian, tag)
	binary.Write(b, binary.BigEndian, typ)
	binary.Write(b, binary.BigEndian, off)
	binary.Write(b, binary.BigEndian, cnt)
}
