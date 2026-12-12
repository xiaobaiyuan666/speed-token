package settings

import "testing"

// 护栏送不送检的判定。
func TestUseGuard(t *testing.T) {
	c := DefaultContentSafety()
	if c.GuardMode != GuardOff || c.UseGuard(true, true, true) {
		t.Fatal("默认关闭：一律不送")
	}
	c.GuardMode = GuardAlways
	if !c.UseGuard(true, false, false) || c.UseGuard(false, true, true) {
		t.Fatal("全量：配置了就送，没配置不送")
	}
	c.GuardMode = GuardSample
	if !c.UseGuard(true, true, false) || !c.UseGuard(true, false, true) || c.UseGuard(true, false, false) {
		t.Fatal("抽检：抽中或重点用户才送")
	}
	c.GuardWatchDays = 0
	if c.UseGuard(true, false, true) {
		t.Fatal("watch_days=0 不设重点用户")
	}
	c.Enabled = false
	if c.UseGuard(true, true, true) {
		t.Fatal("总开关关掉一律不送")
	}
}
