package numpack

import (
	"math"
	"math/rand"
	"reflect"
	"testing"
)

// 仅基本类型（无指针、无嵌套、无嵌入）
type allTypes struct {
	B   bool
	I   int
	I8  int8
	I16 int16
	I32 int32
	I64 int64
	U   uint
	U8  uint8
	U16 uint16
	U32 uint32
	U64 uint64
	F32 float32
	F64 float64
	S   string
}

// roundTrip 用首元素作为原型校验无损往返。
func roundTrip(t *testing.T, rows []interface{}) {
	t.Helper()
	packed, err := Pack(rows)
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	got, err := Unpack(packed, rows[0])
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if !reflect.DeepEqual(rows, got) {
		for i := range rows {
			if !reflect.DeepEqual(rows[i], got[i]) {
				t.Fatalf("第 %d 行不一致:\n  原始 %+v\n  还原 %+v", i, rows[i], got[i])
			}
		}
		t.Fatal("DeepEqual 失败但逐行相同？")
	}
}

func TestRoundTripRandomAllTypes(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{1, 2, 7, 1000} {
		rows := make([]interface{}, n)
		for i := range rows {
			rows[i] = allTypes{
				B:   rng.Intn(2) == 0,
				I:   rng.Intn(1000) - 500,
				I8:  int8(rng.Intn(256) - 128),
				I16: int16(rng.Intn(65536) - 32768),
				I32: rng.Int31() - (1 << 30),
				I64: rng.Int63() - (1 << 62),
				U:   uint(rng.Intn(1000)),
				U8:  uint8(rng.Intn(256)),
				U16: uint16(rng.Intn(65536)),
				U32: rng.Uint32(),
				U64: rng.Uint64(), // 含高位 → 触发 bit-cast 路径
				F32: float32(rng.Intn(1000)) / 10,
				F64: float64(rng.Intn(100000)) / 100,
				S:   []string{"a", "bb", "中文", "", "a"}[rng.Intn(5)],
			}
		}
		roundTrip(t, rows)
	}
}

func TestIntEdgeValues(t *testing.T) {
	type row struct {
		A int64
		B uint64
		C int32
	}
	rows := []interface{}{
		row{math.MinInt64, 0, math.MinInt32},
		row{math.MaxInt64, math.MaxUint64, math.MaxInt32},
		row{-1, 1<<63 + 7, -1},
		row{0, 1 << 63, 0},
		row{42, 18446744073709551615, 42},
	}
	roundTrip(t, rows)
}

func TestFloatLossless(t *testing.T) {
	type row struct {
		Clean1 float64
		Clean4 float64
		F32    float32
		Hard   float64 // 无法量化 → raw bits
	}
	rng := rand.New(rand.NewSource(2))
	rows := make([]interface{}, 500)
	for i := range rows {
		rows[i] = row{
			Clean1: float64(rng.Intn(10000)) / 10,
			Clean4: float64(rng.Intn(1000000)) / 10000,
			F32:    float32(rng.Intn(10000)) / 100,
			Hard:   1.0 / float64(rng.Intn(7)+2),
		}
	}
	roundTrip(t, rows)
}

func TestForcedScaleLossy(t *testing.T) {
	type row struct {
		V float64 `numpack:"scale=2"`
	}
	rows := []interface{}{row{1.23456}, row{9.87654}, row{0.005}}
	packed, _ := Pack(rows)
	got, _ := Unpack(packed, row{})
	for i := range rows {
		want := math.Round(rows[i].(row).V*100) / 100
		if math.Abs(got[i].(row).V-want) > 1e-9 {
			t.Fatalf("强制 scale=2: 第 %d 行 want≈%v got %v", i, want, got[i].(row).V)
		}
	}
}

func TestRawFloatTag(t *testing.T) {
	type row struct {
		V float64 `numpack:"raw"`
	}
	rows := []interface{}{row{0.1}, row{math.Pi}, row{1.0 / 3.0}, row{123456.789}}
	roundTrip(t, rows)
}

func TestNegativeZeroSignPreserved(t *testing.T) {
	type row struct {
		F64 float64
		F32 float32
	}
	rows := []interface{}{
		row{math.Copysign(0, -1), float32(math.Copysign(0, -1))},
		row{0, 0},
		row{1.5, 2.5},
	}
	packed, err := Pack(rows)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unpack(packed, row{})
	if err != nil {
		t.Fatal(err)
	}
	g0 := got[0].(row)
	if !math.Signbit(g0.F64) {
		t.Fatalf("F64 负零符号位丢失：%v", g0.F64)
	}
	if !math.Signbit(float64(g0.F32)) {
		t.Fatalf("F32 负零符号位丢失：%v", g0.F32)
	}
	if math.Signbit(got[1].(row).F64) {
		t.Fatal("正零不应变负零")
	}
}

func TestSkipAndUnexported(t *testing.T) {
	type row struct {
		Keep int
		Drop int `numpack:"-"`
		priv int
	}
	rows := []interface{}{row{Keep: 1, Drop: 99, priv: 7}, row{Keep: 2, Drop: 88, priv: 8}}
	packed, err := Pack(rows)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unpack(packed, row{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		g := got[i].(row)
		if g.Keep != rows[i].(row).Keep {
			t.Fatal("Keep 丢失")
		}
		if g.Drop != 0 || g.priv != 0 {
			t.Fatalf("被跳过字段应为零值，得到 Drop=%d priv=%d", g.Drop, g.priv)
		}
	}
}

func TestStringCardinality(t *testing.T) {
	type row struct {
		Low  string
		High string
	}
	rng := rand.New(rand.NewSource(3))
	cats := []string{"common", "rare", "epic"}
	rows := make([]interface{}, 2000)
	for i := range rows {
		rows[i] = row{
			Low:  cats[rng.Intn(len(cats))],
			High: "uid-" + reflectItoa(i),
		}
	}
	roundTrip(t, rows)
}

func TestBoolColumns(t *testing.T) {
	type row struct {
		AllTrue  bool
		AllFalse bool
		Mixed    bool
	}
	rng := rand.New(rand.NewSource(4))
	rows := make([]interface{}, 300)
	for i := range rows {
		rows[i] = row{AllTrue: true, AllFalse: false, Mixed: rng.Intn(2) == 0}
	}
	roundTrip(t, rows)
}

// ---------- 约束校验 ----------

func TestEmptyRejected(t *testing.T) {
	if _, err := Pack([]interface{}{}); err == nil {
		t.Fatal("空切片应报错（无法推断类型）")
	}
}

func TestNonStructElementRejected(t *testing.T) {
	if _, err := Pack([]interface{}{1, 2, 3}); err == nil {
		t.Fatal("非结构体元素应报错")
	}
}

func TestPointerElementRejected(t *testing.T) {
	type foo struct{ X int }
	if _, err := Pack([]interface{}{&foo{X: 1}}); err == nil {
		t.Fatal("指针元素 *foo 应报错")
	}
}

func TestMixedTypesRejected(t *testing.T) {
	type a struct{ X int }
	type b struct{ X int }
	if _, err := Pack([]interface{}{a{1}, b{2}}); err == nil {
		t.Fatal("元素类型不一致应报错")
	}
}

func TestPointerFieldRejected(t *testing.T) {
	type row struct {
		P *int
	}
	if _, err := Pack([]interface{}{row{}}); err == nil {
		t.Fatal("指针字段应报错")
	}
}

func TestNestedStructFieldRejected(t *testing.T) {
	type inner struct{ A int }
	type row struct {
		N inner
	}
	if _, err := Pack([]interface{}{row{}}); err == nil {
		t.Fatal("嵌套结构体字段应报错")
	}
}

func TestSliceFieldRejected(t *testing.T) {
	type row struct {
		S []int
	}
	if _, err := Pack([]interface{}{row{S: []int{1}}}); err == nil {
		t.Fatal("切片字段应报错")
	}
}

func TestArrayFieldRejected(t *testing.T) {
	type row struct {
		A [3]int
	}
	if _, err := Pack([]interface{}{row{}}); err == nil {
		t.Fatal("数组字段应报错")
	}
}

func TestMapFieldRejected(t *testing.T) {
	type row struct {
		M map[string]int
	}
	if _, err := Pack([]interface{}{row{}}); err == nil {
		t.Fatal("map 字段应报错")
	}
}

func TestEmbeddedRejected(t *testing.T) {
	type base struct{ A, B int }
	type row struct {
		base
		C int
	}
	if _, err := Pack([]interface{}{row{base{1, 2}, 3}}); err == nil {
		t.Fatal("嵌入字段应报错")
	}
}

func TestFieldReorderRejected(t *testing.T) {
	type swap1 struct {
		Age   int
		Score int
	}
	type swap2 struct {
		Score int
		Age   int
	}
	packed, err := Pack([]interface{}{swap1{Age: 30, Score: 99}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Unpack(packed, swap2{}); err == nil {
		t.Fatal("字段重排应被列名校验拒绝")
	}
}

func TestProtoPointerOK(t *testing.T) {
	type row struct{ X, Y int }
	packed, err := Pack([]interface{}{row{1, 2}, row{3, 4}})
	if err != nil {
		t.Fatal(err)
	}
	// 原型用指针也应可以（仅作类型载体）
	got, err := Unpack(packed, &row{})
	if err != nil {
		t.Fatal(err)
	}
	if got[1].(row).Y != 4 {
		t.Fatalf("还原错误：%+v", got[1])
	}
}

func TestCorruptInputNoPanic(t *testing.T) {
	type row struct {
		A int
		S string
	}
	good, _ := Pack([]interface{}{row{1, "x"}, row{2, "y"}})
	corruptions := [][]byte{
		nil, {}, []byte("not-numpack-data"), good[:5], good[:len(good)/2],
	}
	mutated := append([]byte(nil), good...)
	for i := range mutated {
		mutated[i] ^= 0xFF
	}
	corruptions = append(corruptions, mutated)
	for i := 5; i < len(good); i++ {
		c := append([]byte(nil), good...)
		c[i] ^= 0x5A
		corruptions = append(corruptions, c)
	}
	for i, c := range corruptions {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("第 %d 个损坏输入触发了 panic: %v", i, r)
				}
			}()
			_, _ = Unpack(c, row{}) // 只要不 panic 即可
		}()
	}
}

func reflectItoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	p := len(buf)
	for i > 0 {
		p--
		buf[p] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[p:])
}
