package admin

import (
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/settings"
)

// 内容安全设置都归到「内容安全」分组、有中文名；关总开关、关输出检查、改失败策略要另一名超管复核；
// 枚举型与流式分段参数有校验。
func TestContentSafetySettingsMeta(t *testing.T) {
	for _, k := range settings.ContentSafetyKeys {
		if g := settingGroupOf(k); g != "content_safety" {
			t.Fatalf("%s 分组 %q", k, g)
		}
		if settingLabels[k] == "" {
			t.Fatalf("%s 没有中文名", k)
		}
	}
	for _, k := range []string{settings.ContentSafetyEnabled, settings.ContentSafetyOutputEnabled, settings.ContentSafetyFailMode} {
		if !requiresReview(k) {
			t.Fatalf("%s 应要复核", k)
		}
	}
	if requiresReview(settings.ContentSafetyQPSLimit) {
		t.Fatal("参数类不需要复核")
	}
	def := []byte(`"closed_input_open_output"`)
	if _, err := validateSetting(settings.ContentSafetyFailMode, def, []byte(`"bogus"`)); err == nil {
		t.Fatal("失败策略只能取三个值")
	}
	if v, err := validateSetting(settings.ContentSafetyFailMode, def, []byte(`"closed"`)); err != nil || string(v) != `"closed"` {
		t.Fatal(err)
	}
	if _, err := validateSetting(settings.ContentHitMetaDays, []byte(`365`), []byte(`30`)); err == nil {
		t.Fatal("元数据留存不能低于 190 天")
	}
	cand := map[string][]byte{settings.ContentSafetyStreamFirstChars: []byte(`150`), settings.ContentSafetyStreamSegmentChars: []byte(`1990`),
		settings.ContentSafetyStreamOverlapChars: []byte(`50`)}
	if err := crossCheck(t.Context(), nil, cand, map[string]bool{settings.ContentSafetyStreamSegmentChars: true}); err == nil {
		t.Fatal("每段加重叠超过 2000 应拒绝")
	}
	cand[settings.ContentSafetyStreamSegmentChars] = []byte(`500`)
	if err := crossCheck(t.Context(), nil, cand, map[string]bool{settings.ContentSafetyStreamSegmentChars: true}); err != nil {
		t.Fatal(err)
	}
	// 护栏模式改动不需要复核；枚举与范围校验；没配护栏时只能是 off
	if requiresReview(settings.ContentSafetyGuardMode) || requiresReview(settings.ContentSafetyGuardSamplePercent) {
		t.Fatal("护栏模式与抽检比例不需要复核")
	}
	if _, err := validateSetting(settings.ContentSafetyGuardMode, []byte(`"off"`), []byte(`"half"`)); err == nil {
		t.Fatal("护栏模式只能取 off / sample / always")
	}
	if _, err := validateSetting(settings.ContentSafetyGuardSamplePercent, []byte(`10`), []byte(`101`)); err == nil {
		t.Fatal("抽检比例不超过 100")
	}
	if err := checkGuardMode(&app.Deps{}, settings.ContentSafetyGuardMode, []byte(`"sample"`)); err == nil || err.Error() == "" {
		t.Fatal("没配护栏时不能改成 sample")
	}
	if err := checkGuardMode(&app.Deps{}, settings.ContentSafetyGuardMode, []byte(`"off"`)); err != nil {
		t.Fatal(err)
	}
	if err := checkGuardMode(&app.Deps{GuardConfigured: true}, settings.ContentSafetyGuardMode, []byte(`"always"`)); err != nil {
		t.Fatal(err)
	}
}
