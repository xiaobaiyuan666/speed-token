//go:build !race

package tokenizer

// raceSlowdown：不开 -race 时耗时断言按原上限。
const raceSlowdown = 1
