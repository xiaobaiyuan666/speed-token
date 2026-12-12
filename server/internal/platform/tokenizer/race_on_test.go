//go:build race

package tokenizer

// raceSlowdown 放宽耗时断言的绝对上限：-race 下分词与 JSON 解析慢 5～10 倍（只影响测试）。
const raceSlowdown = 10
