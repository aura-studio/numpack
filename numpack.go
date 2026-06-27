// Package numpack —— 纯内存的 []interface{}(结构体) ↔ []byte 数值压缩库。
//
// 只做两件事，全程在内存里，不碰文件：
//
//	packed, err := numpack.Pack(rows)               // []interface{} -> []byte
//	rows,   err := numpack.Unpack(packed, Proto{})  // []byte -> []interface{}
//
// 约束（不满足一律明确报错，绝不静默出错）：
//   - 入参必须是 []interface{}，每个元素必须是**结构体值**（同一类型）。
//   - 字段只支持 Go **基本类型**：bool、int/int8..int64、uint/uint8..uint64、
//     float32/float64、string。
//   - **不支持指针、不支持嵌套（结构体/数组/切片/map 等复合类型）、不支持嵌入字段。**
//   - 因为不支持指针，所以没有 NULL —— 每个字段恒有值。
//
// 压缩原理（自底向上四层）：
//  1. 把每个字段抽成“列”，同分布的值连续存放。
//  2. 浮点量化：自动探测每列小数位 scale，×10^scale 转 int64，逐值精确往返校验保证无损；
//     探测不到就退化为原始 IEEE754 bits，仍无损。
//  3. 每列自适应整数编码：Delta+ZigZag varint / FOR+bitpack / RLE / 原始 varint / Raw64 取最小；
//     字符串列 = 字典 + bitpack 下标；bool 当 0/1 整数列。
//  4. 熵编码收尾：整块用 LZMA(xz-9) 与 zstd(最高档) 各压一遍取更小者。
//
// 结构体 tag：
//
//	`numpack:"-"`        跳过该字段
//	`numpack:"列名"`      列名覆盖（仅影响 Stat 显示与列名校验）
//	`numpack:"scale=3"`  强制浮点量化到 3 位小数（可有损，主动以精度换体积）
//	`numpack:"raw"`      强制浮点存原始 IEEE754 bits（跳过量化）
package numpack

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// 逻辑列类型（写进格式，1 字节）
const (
	lBool   = 0 // 0/1 整数列
	lInt    = 1 // 有符号整数
	lUint   = 2 // 无符号整数（按位 bit-cast 进 int64，无损）
	lFloat  = 3 // 量化浮点：int64 + scale
	lFloatR = 4 // 原始浮点 bits（无法/不愿量化）
	lString = 5 // 字典编码
)

// 整数列编码器 id（payload 首字节）
const (
	cDeltaVar = 0 // Delta + ZigZag + varint：单调/缓变列
	cForPack  = 1 // Frame-of-Reference + bit-pack：值域集中
	cRLE      = 2 // 游程：大量重复
	cRawVar   = 3 // 原始 ZigZag varint：兜底
	cRaw64    = 4 // 定宽 8 字节：大而随机、或 uint64 高位
)

const maxAutoScale = 9 // 自动量化最多试到 10^9

const magicInner = "NPK3"

// ============================================================
// 字段计划
// ============================================================

type fieldPlan struct {
	idx     int          // 在结构体中的字段下标
	name    string       // 列名
	kind    reflect.Kind // 字段 kind
	logical byte         // 逻辑列类型
	scale   int          // -1=自动；>=0=强制
	rawFlt  bool         // 强制浮点原始 bits
}

func buildPlan(rt reflect.Type) ([]fieldPlan, error) {
	if rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("numpack: 需要结构体，得到 %s", rt.Kind())
	}
	var plan []fieldPlan
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Anonymous {
			return nil, fmt.Errorf("numpack: 不支持嵌入字段 %s（请展开为显式字段）", f.Name)
		}
		if !f.IsExported() {
			continue // 不可导出字段反射无法读写，跳过
		}
		name, scale, raw, skip := parseTag(f)
		if skip {
			continue
		}
		if name == "" {
			name = f.Name
		}
		logical, err := classify(f.Type, raw)
		if err != nil {
			return nil, fmt.Errorf("numpack: 字段 %s %w", f.Name, err)
		}
		plan = append(plan, fieldPlan{idx: i, name: name, kind: f.Type.Kind(), logical: logical, scale: scale, rawFlt: raw})
	}
	if len(plan) == 0 {
		return nil, errors.New("numpack: 没有可编码的导出字段")
	}
	return plan, nil
}

// classify 只接受基本类型；指针/结构体/数组/切片/map/接口/复数等一律拒绝。
func classify(t reflect.Type, raw bool) (byte, error) {
	switch t.Kind() {
	case reflect.Bool:
		return lBool, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return lInt, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return lUint, nil
	case reflect.Float32, reflect.Float64:
		if raw {
			return lFloatR, nil
		}
		return lFloat, nil
	case reflect.String:
		return lString, nil
	}
	return 0, fmt.Errorf("类型 %s 不支持（仅支持 bool/整数/浮点/字符串基本类型；不支持指针/嵌套/复合类型）", t.Kind())
}

func parseTag(f reflect.StructField) (name string, scale int, raw, skip bool) {
	scale = -1
	tag := f.Tag.Get("numpack")
	if tag == "" {
		return "", -1, false, false
	}
	for i, tok := range strings.Split(tag, ",") {
		tok = strings.TrimSpace(tok)
		switch {
		case tok == "-":
			return "", -1, false, true
		case tok == "raw":
			raw = true
		case strings.HasPrefix(tok, "scale="):
			if v, err := strconv.Atoi(tok[len("scale="):]); err == nil {
				scale = v
			}
		case i == 0 && !strings.Contains(tok, "="):
			name = tok
		}
	}
	return name, scale, raw, false
}

// ============================================================
// 类型校验
// ============================================================

// structTypeOf 校验：非空、每个元素是同一种结构体值（非指针、非其它）。
func structTypeOf(rows []interface{}) (reflect.Type, error) {
	if len(rows) == 0 {
		return nil, errors.New("numpack: 空切片，无法推断结构体类型")
	}
	rt := reflect.TypeOf(rows[0])
	if rt == nil {
		return nil, errors.New("numpack: 元素不能为 nil")
	}
	if rt.Kind() == reflect.Ptr {
		return nil, fmt.Errorf("numpack: 不支持指针元素，请传结构体值而非 *%s", rt.Elem().Name())
	}
	if rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("numpack: 元素必须是结构体，得到 %s", rt.Kind())
	}
	for i := 1; i < len(rows); i++ {
		if ti := reflect.TypeOf(rows[i]); ti != rt {
			return nil, fmt.Errorf("numpack: 第 %d 个元素类型 %v 与首元素 %v 不一致", i, ti, rt)
		}
	}
	return rt, nil
}

// protoType 从原型值取目标结构体类型（允许传结构体或其指针作为类型载体）。
func protoType(proto interface{}) (reflect.Type, error) {
	if proto == nil {
		return nil, errors.New("numpack: proto 不能为 nil")
	}
	rt := reflect.TypeOf(proto)
	for rt.Kind() == reflect.Ptr {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("numpack: proto 必须是结构体（或其指针），得到 %s", rt.Kind())
	}
	return rt, nil
}

// ============================================================
// 对外 API
// ============================================================

// Pack 把 []interface{}(结构体) 压成一段 []byte。
func Pack(rows []interface{}) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("numpack: Pack 失败: %v", r)
		}
	}()
	rt, err := structTypeOf(rows)
	if err != nil {
		return nil, err
	}
	plan, err := buildPlan(rt)
	if err != nil {
		return nil, err
	}
	vals := make([]reflect.Value, len(rows))
	for i := range rows {
		vals[i] = reflect.ValueOf(rows[i])
	}
	inner, _ := encodeAll(vals, len(rows), plan)
	return compressBest(inner), nil
}

// Unpack 把 Pack 产生的 []byte 还原回 []interface{}。
// proto 是目标结构体的原型值（如 Foo{} 或 &Foo{}），仅用于确定类型。
// 对损坏/与原型不符的输入返回 error，不会 panic。
func Unpack(data []byte, proto interface{}) (out []interface{}, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("numpack: Unpack 失败（数据可能损坏或与原型不符）: %v", r)
		}
	}()
	rt, err := protoType(proto)
	if err != nil {
		return nil, err
	}
	plan, err := buildPlan(rt)
	if err != nil {
		return nil, err
	}
	inner, _, err := decompressOuter(data)
	if err != nil {
		return nil, err
	}
	return decodeAll(inner, rt, plan)
}

// ColStat 单列编码统计。
type ColStat struct {
	Name         string
	Logical      string
	Codec        string
	Bytes        int
	BitsPerValue float64
}

// Report Pack 的体积/编码分析。
type Report struct {
	Rows        int
	Cols        []ColStat
	InnerBytes  int    // 列式编码后、熵编码前
	PackedBytes int    // 最终输出
	Backend     string // store / zstd-best / xz-lzma9
}

// Stat 返回逐列编码详情与体积（用于分析，不影响 Pack 结果）。
func Stat(rows []interface{}) (rep Report, err error) {
	defer func() {
		if r := recover(); r != nil {
			rep, err = Report{}, fmt.Errorf("numpack: Stat 失败: %v", r)
		}
	}()
	rt, err := structTypeOf(rows)
	if err != nil {
		return Report{}, err
	}
	plan, err := buildPlan(rt)
	if err != nil {
		return Report{}, err
	}
	vals := make([]reflect.Value, len(rows))
	for i := range rows {
		vals[i] = reflect.ValueOf(rows[i])
	}
	inner, cols := encodeAll(vals, len(rows), plan)
	packed := compressBest(inner)
	_, backend, _ := decompressOuter(packed)
	return Report{
		Rows: len(rows), Cols: cols,
		InnerBytes: len(inner), PackedBytes: len(packed), Backend: backend,
	}, nil
}

func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "numpack 报告：%d 行 × %d 列\n", r.Rows, len(r.Cols))
	fmt.Fprintln(&b, "  各列实际编码（bit/值 = 列式编码后、熵编码前）：")
	for _, c := range r.Cols {
		fmt.Fprintf(&b, "    %-14s %-7s %-22s %8s  %6.2f bit/值\n",
			c.Name, c.Logical, c.Codec, human(int64(c.Bytes)), c.BitsPerValue)
	}
	fmt.Fprintf(&b, "  列式内层=%s → 最终=%s（后端=%s）\n",
		human(int64(r.InnerBytes)), human(int64(r.PackedBytes)), r.Backend)
	return b.String()
}

// ============================================================
// 编码：[]struct → 列式 inner blob
// ============================================================

func encodeAll(vals []reflect.Value, n int, plan []fieldPlan) ([]byte, []ColStat) {
	var buf bytes.Buffer
	buf.WriteString(magicInner)
	putUvarint(&buf, uint64(n))
	putUvarint(&buf, uint64(len(plan)))

	stats := make([]ColStat, len(plan))
	for ci, fp := range plan {
		payload, logical, scale, detail := encodeColumn(vals, n, fp)
		// 列头
		writeStr(&buf, fp.name)
		buf.WriteByte(logical)
		buf.WriteByte(byte(clampScale(scale)))
		putUvarint(&buf, uint64(len(payload)))
		buf.Write(payload)

		stats[ci] = ColStat{
			Name: fp.name, Logical: logicalName(logical),
			Codec: detail, Bytes: len(payload), BitsPerValue: bpv(payload, n),
		}
	}
	return buf.Bytes(), stats
}

// encodeColumn 抽取一列并编码，返回 payload、解析后的逻辑类型与 scale、编码描述。
func encodeColumn(vals []reflect.Value, n int, fp fieldPlan) ([]byte, byte, int, string) {
	switch fp.logical {
	case lBool, lInt, lUint:
		xs := make([]int64, n)
		for r := 0; r < n; r++ {
			fv := vals[r].Field(fp.idx)
			switch fp.logical {
			case lBool:
				if fv.Bool() {
					xs[r] = 1
				}
			case lInt:
				xs[r] = fv.Int()
			case lUint:
				xs[r] = int64(fv.Uint()) // 按位 bit-cast，无损
			}
		}
		codec, p := encodeInts(xs)
		return p, fp.logical, 0, codecName(codec)

	case lFloat, lFloatR:
		fs := make([]float64, n)
		for r := 0; r < n; r++ {
			fs[r] = vals[r].Field(fp.idx).Float()
		}
		return encodeFloatColumn(fs, fp)

	case lString:
		ss := make([]string, n)
		for r := 0; r < n; r++ {
			ss[r] = vals[r].Field(fp.idx).String()
		}
		p := encodeStrings(ss)
		d, w := strStats(ss)
		return p, lString, 0, fmt.Sprintf("字典%d项+%dbit下标", d, w)
	}
	panic(fmt.Sprintf("numpack: 未知逻辑类型 %d", fp.logical))
}

// 浮点列：强制 raw / 强制 scale / 自动探测无损 scale / 退化为 raw bits。
func encodeFloatColumn(fvals []float64, fp fieldPlan) ([]byte, byte, int, string) {
	isF32 := fp.kind == reflect.Float32

	tryScale := func(s int) ([]int64, bool) {
		pow := math.Pow10(s)
		out := make([]int64, len(fvals))
		for r, f := range fvals {
			q := math.Round(f * pow)
			if math.Abs(q) >= 1<<62 {
				return nil, false
			}
			// 精确往返校验：还原必须与原值在目标精度下逐位相等；
			// 额外比对符号位，否则 -0.0 会被当成 +0.0 通过（丢符号位）。
			back := float64(int64(q)) / pow
			if isF32 {
				if float32(back) != float32(f) || math.Signbit(back) != math.Signbit(f) {
					return nil, false
				}
			} else if back != f || math.Signbit(back) != math.Signbit(f) {
				return nil, false
			}
			out[r] = int64(q)
		}
		return out, true
	}

	if !fp.rawFlt {
		if fp.scale >= 0 { // 强制 scale（可有损）
			pow := math.Pow10(fp.scale)
			out := make([]int64, len(fvals))
			for r, f := range fvals {
				out[r] = int64(math.Round(f * pow))
			}
			codec, p := encodeInts(out)
			return p, lFloat, fp.scale, fmt.Sprintf("×10^%d 强制 %s", fp.scale, codecName(codec))
		}
		for s := 0; s <= maxAutoScale; s++ { // 自动探测最小无损 scale
			if out, ok := tryScale(s); ok {
				codec, p := encodeInts(out)
				return p, lFloat, s, fmt.Sprintf("×10^%d %s", s, codecName(codec))
			}
		}
	}
	// 退化：原始 IEEE754 64bit
	b := make([]byte, 8*len(fvals))
	for r, f := range fvals {
		binary.LittleEndian.PutUint64(b[r*8:], math.Float64bits(f))
	}
	return b, lFloatR, 0, "原始 IEEE754 64bit"
}

// ============================================================
// 解码：列式 inner blob → []interface{}
// ============================================================

func decodeAll(blob []byte, rt reflect.Type, plan []fieldPlan) ([]interface{}, error) {
	rd := &reader{b: blob}
	if !rd.expect(magicInner) {
		return nil, errors.New("numpack: 数据头不匹配")
	}
	n := int(rd.uvarint())
	nCol := int(rd.uvarint())
	if nCol != len(plan) {
		return nil, fmt.Errorf("numpack: 列数不符（数据 %d，原型 %d）—— 原型可能与压缩时不一致", nCol, len(plan))
	}

	structs := make([]reflect.Value, n)
	for r := 0; r < n; r++ {
		structs[r] = reflect.New(rt).Elem() // 可寻址、可写
	}

	for ci := 0; ci < nCol; ci++ {
		fp := plan[ci]
		name := rd.str()
		logical := rd.byte()
		scale := int(rd.byte())
		plen := int(rd.uvarint())
		payload := rd.take(plen)
		if err := validateCol(fp, name, logical); err != nil {
			return nil, err
		}
		decodeColumnInto(structs, n, fp, logical, scale, payload)
	}

	out := make([]interface{}, n)
	for r := 0; r < n; r++ {
		out[r] = structs[r].Interface()
	}
	return out, nil
}

func validateCol(fp fieldPlan, name string, logical byte) error {
	// 列名必须一致：挡住“字段顺序对调/改名但布局兼容”导致的静默写错值
	if name != fp.name {
		return fmt.Errorf("numpack: 列名不符（数据 %q，原型期望 %q）—— 字段顺序或名称与压缩时不一致", name, fp.name)
	}
	// 允许 float 量化/raw 两种逻辑互通（都映射到浮点字段）
	okFloat := (fp.logical == lFloat || fp.logical == lFloatR) && (logical == lFloat || logical == lFloatR)
	if logical != fp.logical && !okFloat {
		return fmt.Errorf("numpack: 列 %q 类型不符（数据 %s，原型 %s）", name, logicalName(logical), logicalName(fp.logical))
	}
	return nil
}

func decodeColumnInto(structs []reflect.Value, n int, fp fieldPlan, logical byte, scale int, payload []byte) {
	switch logical {
	case lBool, lInt, lUint:
		xs := decodeInts(payload, n)
		for r := 0; r < n; r++ {
			fv := structs[r].Field(fp.idx)
			switch logical {
			case lBool:
				fv.SetBool(xs[r] != 0)
			case lInt:
				fv.SetInt(xs[r])
			case lUint:
				fv.SetUint(uint64(xs[r]))
			}
		}
	case lFloat:
		xs := decodeInts(payload, n)
		pow := math.Pow10(scale)
		for r := 0; r < n; r++ {
			structs[r].Field(fp.idx).SetFloat(float64(xs[r]) / pow)
		}
	case lFloatR:
		for r := 0; r < n; r++ {
			f := math.Float64frombits(binary.LittleEndian.Uint64(payload[r*8:]))
			structs[r].Field(fp.idx).SetFloat(f)
		}
	case lString:
		ss := decodeStrings(payload, n)
		for r := 0; r < n; r++ {
			structs[r].Field(fp.idx).SetString(ss[r])
		}
	default:
		panic(fmt.Sprintf("numpack: 未知逻辑类型 %d", logical))
	}
}

// ============================================================
// 整数列编码引擎（五候选取小）
// ============================================================

func encodeInts(v []int64) (byte, []byte) {
	type cand struct {
		id byte
		b  []byte
	}
	cands := []cand{
		{cDeltaVar, encDeltaVar(v)},
		{cRawVar, encRawVar(v)},
		{cRLE, encRLE(v)},
		{cRaw64, encRaw64(v)},
	}
	if p := encForPack(v); p != nil {
		cands = append(cands, cand{cForPack, p})
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if len(c.b) < len(best.b) {
			best = c
		}
	}
	out := make([]byte, 0, len(best.b)+1)
	out = append(out, best.id)
	return best.id, append(out, best.b...)
}

func decodeInts(p []byte, n int) []int64 {
	if n == 0 {
		return nil
	}
	codec := p[0]
	body := p[1:]
	out := make([]int64, n)
	switch codec {
	case cDeltaVar:
		rd := &reader{b: body}
		var prev int64
		for i := 0; i < n; i++ {
			d := rd.varint()
			if i == 0 {
				prev = d
			} else {
				prev += d
			}
			out[i] = prev
		}
	case cRawVar:
		rd := &reader{b: body}
		for i := 0; i < n; i++ {
			out[i] = rd.varint()
		}
	case cRLE:
		rd := &reader{b: body}
		i := 0
		for i < n {
			val := rd.varint()
			cnt := int(rd.uvarint())
			if cnt <= 0 { // 合法编码不会出现；损坏数据则中止，避免死循环
				panic("numpack: 损坏的 RLE run=0")
			}
			for k := 0; k < cnt && i < n; k++ {
				out[i] = val
				i++
			}
		}
	case cRaw64:
		for i := 0; i < n; i++ {
			out[i] = int64(binary.LittleEndian.Uint64(body[i*8:]))
		}
	case cForPack:
		rd := &reader{b: body}
		min := rd.varint()
		width := uint(rd.byte())
		br := &bitReader{buf: rd.rest()}
		for i := 0; i < n; i++ {
			out[i] = min + int64(br.readBits(width))
		}
	default:
		panic(fmt.Sprintf("numpack: 未知整数 codec %d", codec))
	}
	return out
}

func encDeltaVar(v []int64) []byte {
	var b bytes.Buffer
	var prev int64
	for i, x := range v {
		if i == 0 {
			putVarint(&b, x)
		} else {
			putVarint(&b, x-prev)
		}
		prev = x
	}
	return b.Bytes()
}

func encRawVar(v []int64) []byte {
	var b bytes.Buffer
	for _, x := range v {
		putVarint(&b, x)
	}
	return b.Bytes()
}

func encRLE(v []int64) []byte {
	var b bytes.Buffer
	for i := 0; i < len(v); {
		j := i + 1
		for j < len(v) && v[j] == v[i] {
			j++
		}
		putVarint(&b, v[i])
		putUvarint(&b, uint64(j-i))
		i = j
	}
	return b.Bytes()
}

func encRaw64(v []int64) []byte {
	b := make([]byte, 8*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint64(b[i*8:], uint64(x))
	}
	return b
}

// FOR + bit-pack：减最小值后定宽打包；位宽 > 56 放弃（避免 bitWriter 溢出）。
func encForPack(v []int64) []byte {
	if len(v) == 0 {
		return nil
	}
	min, max := v[0], v[0]
	for _, x := range v {
		if x < min {
			min = x
		}
		if x > max {
			max = x
		}
	}
	span := uint64(max) - uint64(min) // mod 2^64，配合 width 检查安全
	width := bitWidth(span)
	if width > 56 {
		return nil
	}
	var b bytes.Buffer
	putVarint(&b, min)
	b.WriteByte(byte(width))
	bw := &bitWriter{}
	for _, x := range v {
		bw.writeBits(uint64(x)-uint64(min), width)
	}
	b.Write(bw.bytes())
	return b.Bytes()
}

// ============================================================
// 字符串列：字典 + bit-pack 下标
// ============================================================

func encodeStrings(col []string) []byte {
	dict := []string{}
	idx := map[string]int{}
	codes := make([]uint64, len(col))
	for i, s := range col {
		k, ok := idx[s]
		if !ok {
			k = len(dict)
			idx[s] = k
			dict = append(dict, s)
		}
		codes[i] = uint64(k)
	}
	var b bytes.Buffer
	putUvarint(&b, uint64(len(dict)))
	for _, s := range dict {
		writeStr(&b, s)
	}
	width := uint(0)
	if len(dict) > 1 {
		width = bitWidth(uint64(len(dict) - 1))
	}
	b.WriteByte(byte(width))
	bw := &bitWriter{}
	for _, c := range codes {
		bw.writeBits(c, width)
	}
	b.Write(bw.bytes())
	return b.Bytes()
}

func decodeStrings(p []byte, n int) []string {
	rd := &reader{b: p}
	dn := int(rd.uvarint())
	if dn < 0 || dn > n { // 字典项数不可能超过行数；损坏数据则中止，避免巨额分配
		panic("numpack: 损坏的字典大小")
	}
	dict := make([]string, dn)
	for i := 0; i < dn; i++ {
		dict[i] = rd.str()
	}
	width := uint(rd.byte())
	br := &bitReader{buf: rd.rest()}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		k := br.readBits(width)
		if int(k) < dn {
			out[i] = dict[k]
		}
	}
	return out
}

// ============================================================
// 熵编码后端：xz vs zstd 取小
// ============================================================

func compressBest(inner []byte) []byte {
	z := zstdBytes(inner)
	x := xzBytes(inner)
	best, tag := inner, byte(0)
	if z != nil && len(z) < len(best) {
		best, tag = z, 1
	}
	if x != nil && len(x) < len(best) {
		best, tag = x, 2
	}
	out := make([]byte, 0, len(best)+5)
	out = append(out, "NPKZ"...)
	out = append(out, tag)
	return append(out, best...)
}

func decompressOuter(raw []byte) ([]byte, string, error) {
	if len(raw) < 5 || string(raw[:4]) != "NPKZ" {
		return nil, "", errors.New("numpack: 不是 numpack 数据")
	}
	body := raw[5:]
	switch raw[4] {
	case 0:
		return body, "store", nil
	case 1:
		r, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		defer r.Close()
		out, err := io.ReadAll(r)
		return out, "zstd-best", err
	case 2:
		r, err := xz.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		out, err := io.ReadAll(r)
		return out, "xz-lzma9", err
	}
	return nil, "", errors.New("numpack: 未知压缩后端")
}

func zstdBytes(in []byte) []byte {
	var b bytes.Buffer
	w, err := zstd.NewWriter(&b, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return nil
	}
	w.Write(in)
	w.Close()
	return b.Bytes()
}

func xzBytes(in []byte) []byte {
	var b bytes.Buffer
	w, err := xz.NewWriter(&b)
	if err != nil {
		return nil
	}
	w.Write(in)
	w.Close()
	return b.Bytes()
}

// ============================================================
// 位流 / varint / 杂项
// ============================================================

type reader struct {
	b   []byte
	pos int
}

func (r *reader) expect(s string) bool {
	if r.pos+len(s) > len(r.b) || string(r.b[r.pos:r.pos+len(s)]) != s {
		return false
	}
	r.pos += len(s)
	return true
}
func (r *reader) byte() byte { v := r.b[r.pos]; r.pos++; return v }

// uvarint/varint 在数据损坏（读不动/溢出，k<=0）时 panic，
// 由 Unpack 的 recover 转成 error —— 保证永不静默卡死。
func (r *reader) uvarint() uint64 {
	v, k := binary.Uvarint(r.b[r.pos:])
	if k <= 0 {
		panic("numpack: 损坏的 uvarint")
	}
	r.pos += k
	return v
}
func (r *reader) varint() int64 {
	v, k := binary.Varint(r.b[r.pos:])
	if k <= 0 {
		panic("numpack: 损坏的 varint")
	}
	r.pos += k
	return v
}
func (r *reader) take(n int) []byte { s := r.b[r.pos : r.pos+n]; r.pos += n; return s }
func (r *reader) rest() []byte      { return r.b[r.pos:] }
func (r *reader) str() string {
	n := int(r.uvarint())
	return string(r.take(n))
}

func putUvarint(b *bytes.Buffer, v uint64) {
	var t [10]byte
	b.Write(t[:binary.PutUvarint(t[:], v)])
}
func putVarint(b *bytes.Buffer, v int64) {
	var t [10]byte
	b.Write(t[:binary.PutVarint(t[:], v)])
}
func writeStr(b *bytes.Buffer, s string) {
	putUvarint(b, uint64(len(s)))
	b.WriteString(s)
}

type bitWriter struct {
	buf  []byte
	cur  uint64
	nbit uint
}

func (w *bitWriter) writeBits(v uint64, width uint) {
	if width == 0 {
		return
	}
	w.cur |= (v & maskBits(width)) << w.nbit
	w.nbit += width
	for w.nbit >= 8 {
		w.buf = append(w.buf, byte(w.cur))
		w.cur >>= 8
		w.nbit -= 8
	}
}
func (w *bitWriter) bytes() []byte {
	if w.nbit > 0 {
		w.buf = append(w.buf, byte(w.cur))
		w.cur, w.nbit = 0, 0
	}
	return w.buf
}

type bitReader struct {
	buf  []byte
	pos  int
	cur  uint64
	nbit uint
}

func (r *bitReader) readBits(width uint) uint64 {
	if width == 0 {
		return 0
	}
	for r.nbit < width {
		var b byte
		if r.pos < len(r.buf) {
			b = r.buf[r.pos]
			r.pos++
		}
		r.cur |= uint64(b) << r.nbit
		r.nbit += 8
	}
	v := r.cur & maskBits(width)
	r.cur >>= width
	r.nbit -= width
	return v
}

func bitWidth(x uint64) uint {
	w := uint(0)
	for x > 0 {
		w++
		x >>= 1
	}
	return w
}
func maskBits(w uint) uint64 {
	if w >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << w) - 1
}

func strStats(col []string) (int, uint) {
	seen := map[string]struct{}{}
	for _, s := range col {
		seen[s] = struct{}{}
	}
	d := len(seen)
	if d <= 1 {
		return d, 0
	}
	return d, bitWidth(uint64(d - 1))
}

func bpv(p []byte, n int) float64 {
	if n == 0 {
		return 0
	}
	return float64(len(p)) * 8 / float64(n)
}

func clampScale(s int) int {
	if s < 0 {
		return 0
	}
	if s > 255 {
		return 255
	}
	return s
}

func logicalName(l byte) string {
	switch l {
	case lBool:
		return "BOOL"
	case lInt:
		return "INT"
	case lUint:
		return "UINT"
	case lFloat:
		return "FLOAT"
	case lFloatR:
		return "FLOATR"
	case lString:
		return "STR"
	}
	return "?"
}

func codecName(id byte) string {
	switch id {
	case cDeltaVar:
		return "delta+zigzag varint"
	case cForPack:
		return "FOR+bitpack"
	case cRLE:
		return "RLE 游程"
	case cRawVar:
		return "raw zigzag varint"
	case cRaw64:
		return "raw 64bit"
	}
	return "?"
}

func human(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.2f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
