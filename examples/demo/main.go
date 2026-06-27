// demo —— numpack 内存压缩演示。
// 在内存里造一批 []struct，用 numpack.Pack/Unpack 压缩还原，
// 打印逐列编码报告，并与常见“内存序列化”做法对比体积。
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"reflect"

	"github.com/klauspost/compress/zstd"

	"github.com/aura-studio/numpack"
)

// 一张典型的游戏数值表行（仅基本类型）
type Monster struct {
	ID       int64   // 自增
	Level    int32   // 缓慢递增
	HP       int64   // 单调增
	MP       int32   //
	Attack   float64 // 1 位小数 → 自动量化
	Defense  int32   // 值域集中
	CritRate float64 // 4 位小数
	DropRate float32 // 2 位小数
	Exp      int64   // 单调增
	Rarity   string  // 低基数枚举
	Skill    string  // 低基数枚举
	Boss     bool    // 大量重复
}

func main() {
	const n = 50000
	rows := gen(n) // []Monster（基准用其自然形态）

	// numpack 要求 []interface{}（每个元素是结构体值）
	rowsI := make([]interface{}, n)
	for i := range rows {
		rowsI[i] = rows[i]
	}

	// ---- 压缩 ----
	packed, err := numpack.Pack(rowsI)
	must(err)
	report, err := numpack.Stat(rowsI)
	must(err)

	// ---- 还原 + 无损校验 ----
	got, err := numpack.Unpack(packed, Monster{})
	must(err)
	lossless := reflect.DeepEqual(rowsI, got)

	// ---- 基准：常见“内存里存 []struct”做法（用原生 []Monster）----
	gobRaw := gobBytes(rows)
	gobZstd := zstdBytes(gobRaw)
	jsonRaw := jsonBytes(rows)
	jsonGz := gzipBytes(jsonRaw)

	fmt.Print(report.String())

	fmt.Println("\n体积对比（越小越好）：")
	base := float64(len(gobRaw))
	line := func(name string, sz int) {
		fmt.Printf("  %-26s %10s   ×%.2f vs gob   省 %5.1f%%\n",
			name, human(sz), base/float64(sz), 100*(1-float64(sz)/base))
	}
	line("gob 原始", len(gobRaw))
	line("gob + zstd (常见做法)", len(gobZstd))
	line("json + gzip", len(jsonGz))
	line("numpack（本方案）", len(packed))

	fmt.Printf("\nnumpack 比 gob+zstd 再小 %.2f 倍；往返无损：%v\n",
		float64(len(gobZstd))/float64(len(packed)), lossless)
	if !lossless {
		fmt.Println("⚠️ 往返不一致！")
	}
}

func gen(n int) []Monster {
	rng := rand.New(rand.NewSource(42))
	rarities := []string{"common", "common", "common", "rare", "epic", "legendary"}
	skills := []string{"slash", "fireball", "heal", "shield", "thunder", "frost", "drain"}
	rows := make([]Monster, n)
	hp := int64(100)
	exp := int64(0)
	for i := 0; i < n; i++ {
		level := int32(i/50 + 1)
		hp += int64(5 + rng.Intn(10))
		exp += int64(100 + int(level)*10)
		m := Monster{
			ID:       int64(i + 1),
			Level:    level,
			HP:       hp,
			MP:       int32(50 + int(level)*3 + rng.Intn(20)),
			Attack:   float64(10+int(level)) + float64(rng.Intn(10))/10,
			Defense:  int32(5 + int(level) + rng.Intn(5)),
			CritRate: math.Round((0.02+rng.Float64()*0.18)*10000) / 10000,
			DropRate: float32(math.Round(rng.Float64()*0.05*100) / 100),
			Exp:      exp,
			Rarity:   rarities[rng.Intn(len(rarities))],
			Skill:    skills[rng.Intn(len(skills))],
			Boss:     rng.Intn(20) == 0,
		}
		rows[i] = m
	}
	return rows
}

// ---- 基准编码器 ----

func gobBytes(v any) []byte {
	var b bytes.Buffer
	must(gob.NewEncoder(&b).Encode(v))
	return b.Bytes()
}
func jsonBytes(v any) []byte {
	b, err := json.Marshal(v)
	must(err)
	return b
}
func gzipBytes(in []byte) []byte {
	var b bytes.Buffer
	w, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	w.Write(in)
	w.Close()
	return b.Bytes()
}
func zstdBytes(in []byte) []byte {
	var b bytes.Buffer
	w, _ := zstd.NewWriter(&b, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	w.Write(in)
	w.Close()
	return b.Bytes()
}

func human(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.2f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
func must(err error) {
	if err != nil {
		panic(err)
	}
}
