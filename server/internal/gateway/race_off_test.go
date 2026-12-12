//go:build !race

package gateway

// raceSlowdown：不开 -race 时耗时断言按原上限。
const raceSlowdown = 1
