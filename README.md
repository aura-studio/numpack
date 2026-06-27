# numpack —— 纯内存的 []interface{}(结构体) 数值压缩库

只做两件事，全程在内存里，**不碰文件**：

```go
packed, err := numpack.Pack(rows)               // []interface{} -> []byte
rows,   err := numpack.Unpack(packed, Proto{})  // []byte -> []interface{}
report, _  := numpack.Stat(rows)                // 逐列编码 + 体积分析（可选）
```

`rows` 是 `[]interface{}`，每个元素必须是**同一种结构体值**。
`Unpack` 第二参数是目标结构体的原型值（`Proto{}` 或 `&Proto{}`），仅用于确定类型；
返回的 `[]interface{}` 每个元素是 `Proto` 结构体值。

## 压缩原理（自底向上四层）

1. **反射拆列**：把 `[]struct` 的每个字段抽成一“列”，同分布的值连续存放。
2. **浮点量化**：自动探测每个浮点列的小数位 `scale`，`×10^scale` 转 `int64`。
   用**精确往返校验**逐值确认无损（float32 也按 float32 精度比对）；探测不到就退化为原始
   IEEE754 bits，仍然无损。
3. **每列自适应整数编码**：在
   `Delta+ZigZag varint` / `FOR+bitpack` / `RLE` / `原始 varint` / `Raw64` 里逐一试编取最小；
   字符串列 = 字典 + bitpack 下标；bool 当 0/1 整数列。
4. **熵编码收尾**：整块列式数据用 `LZMA(xz-9)` 与 `zstd(最高档)` 各压一遍取更小者。

## 支持的字段类型 —— 仅 Go 基本类型

`bool`、`int/int8/16/32/64`、`uint/uint8/16/32/64`、`float32/float64`、`string`。

**不支持**（一律明确报错，绝不静默出错）：指针、嵌套（结构体/数组/切片/map 等复合类型）、
嵌入字段、复数、`uintptr`。因为不支持指针，所以**没有 NULL**，每个字段恒有值。

结构体 tag：

| tag | 含义 |
|---|---|
| `numpack:"-"` | 跳过该字段 |
| `numpack:"列名"` | 列名覆盖（仅影响 Stat 显示与列名校验） |
| `numpack:"scale=3"` | 强制量化到 3 位小数（**可有损**，主动选择以换更小体积） |
| `numpack:"raw"` | 强制存原始浮点 bits（跳过量化） |

## 校验与健壮性

- 入参非 `[]interface{}`、元素非结构体、元素类型不一致、元素是指针 → 报错。
- 字段含指针/嵌套/复合/嵌入/不支持类型 → 报错。
- `Unpack` 按**列名 + 类型**校验，字段顺序对调/改名/类型不符 → 报错（不会写错值）。
- 损坏或非本库产生的 `[]byte` 传入 `Unpack` → 返回 error，**不会 panic 或死循环**。

## 实测（50000 行 × 12 列 游戏数值表，见 examples/demo）

| 方案 | 体积 | 相对 gob 原始 |
|---|---|---|
| gob 原始 | 3.27 MB | ×1.00 |
| **gob + zstd（内存里常见做法）** | **953 KB** | ×3.52 |
| json + gzip | 939 KB | ×3.57 |
| **numpack（本方案）** | **222 KB** | **×15.10** |

> numpack 比 gob+zstd 再小 **4.29 倍**，`reflect.DeepEqual` 往返无损。

逐列编码（节选）：`ID/HP/Exp`→delta varint；`Level/Boss`→RLE/bitpack(0.47/1.0 bit/值)；
`Attack ×10¹`、`CritRate ×10⁴`、`DropRate ×10²`→量化；`Rarity/Skill`→字典(2~3 bit/值)。

## 运行

```bash
go test ./...        # 往返/边界/类型测试
go run ./examples/demo  # 压缩 + 体积对比 + 无损校验
```

## 怎么选 number 类型不浪费空间

本库已对每列按真实数据自动选最优编码与位宽，你主要管两点：
1. **只保留真正需要的精度**——能接受降精度就用 `numpack:"scale=N"`，是最大的有损杠杆。
2. **保持整列小数位一致**——别让个别异常值（如某行 6 位小数）抬高整列 scale。

通用原则（也适用 protobuf/struct 设计）：非负用无符号、可能为负且量级小用 zigzag、
带固定小数用定点整数而非 float、值域小用窄类型而非一律 int64/float64。
