package catalog

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/migrations"
)

func TestCheckRefLabel(t *testing.T) {
	ok := []string{"", "DeepSeek 官网", "阿里云百炼官网", "OpenAI 官网公开价", "厂商官网"}
	for _, s := range ok {
		if err := CheckRefLabel(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	bad := []string{
		"https://openai.com/api/pricing", "官网 www.deepseek.com", "help.aliyun.com/zh/model-studio/models",
		"上游平台 DemoCloud 模型广场公示的官方价（与官方价页核对后再改）", "官网价（待确认）", "TODO 官网",
		"这是一段超过四十个字的对外来源说明文字这是一段超过四十个字的对外来源说明文字再加几个字",
	}
	for _, s := range bad {
		if err := CheckRefLabel(s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
}

// 管理端可同时保存对外来源与内部备注；内部备注可以带网址与待办字样。
func TestModelRefNoteRoundTrip(t *testing.T) {
	_, m, _ := setup(t)
	b := validModel("gpt-note")
	b["ref_source"] = "OpenAI 官网"
	b["ref_note"] = "https://openai.com/api/pricing 2026-11-01 读取，下次改价前再核对"
	r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", b, nil)
	if r.Code != 201 {
		t.Fatalf("create: %d %s", r.Code, r.Raw)
	}
	if r.Body["ref_source"] != "OpenAI 官网" || r.Body["ref_note"] != b["ref_note"] {
		t.Fatalf("ref fields: %v / %v", r.Body["ref_source"], r.Body["ref_note"])
	}
}

// 迁移把原出处全文移入内部备注；对外来源只保留原文里第一个网址前的「××官网…」短语，其余留空。
func TestRefNoteMigration(t *testing.T) {
	d, m, _ := setup(t)
	ctx := context.Background()
	raw := map[string]string{
		"mig-ds":   "DeepSeek 官网价格页 api-docs.deepseek.com/zh-cn/quick_start/pricing（高峰时段刊例价）",
		"mig-up":   "上游平台 DemoCloud 模型广场公示的官方价 https://api.provider.example/model-plaza（2026-11-23 读取；与官方价页核对后再改）",
		"mig-todo": "厂商官网（待核对）",
		"mig-lite": "模型引擎 LiteLLM 价格表（引擎版本 v1，条目 x；2026-11-01 导出）",
	}
	for code, src := range raw {
		r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", func() map[string]any { b := validModel(code); b["aliases"] = nil; return b }(), nil)
		if r.Code != 201 {
			t.Fatalf("create %s: %d %s", code, r.Code, r.Raw)
		}
		if _, err := d.DB.Exec(ctx, `UPDATE models_catalog SET ref_source = $2, ref_note = NULL WHERE model_code = $1`, code, src); err != nil {
			t.Fatal(err)
		}
	}
	// 运营在后台已填好对外来源与内部备注的行：迁移不得改动。
	adminSrc, adminNote := "OpenAI 官网", "https://openai.com/api/pricing 2026-11-26 读取"
	{
		b := validModel("mig-admin")
		b["aliases"] = nil
		b["ref_source"], b["ref_note"] = adminSrc, adminNote
		if r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", b, nil); r.Code != 201 {
			t.Fatalf("create mig-admin: %d %s", r.Code, r.Raw)
		}
	}
	sql, err := migrations.FS.ReadFile("archive/20261204100201_ux2_buyer_ref_note.sql")
	if err != nil {
		t.Fatal(err)
	}
	// 执行两次：第二次必须是空操作，不得把已拆出的短标签再覆盖进 ref_note。
	for i := 0; i < 2; i++ {
		if _, err := d.DB.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("run migration #%d: %v", i+1, err)
		}
	}
	{
		var src, note *string
		if err := d.DB.QueryRow(ctx, `SELECT ref_source, ref_note FROM models_catalog WHERE model_code = 'mig-admin'`).Scan(&src, &note); err != nil {
			t.Fatal(err)
		}
		if src == nil || *src != adminSrc || note == nil || *note != adminNote {
			t.Errorf("mig-admin changed by migration: source %v note %v", src, note)
		}
	}
	want := map[string]string{"mig-ds": "DeepSeek 官网价格页", "mig-up": "", "mig-todo": "", "mig-lite": ""}
	for code, w := range want {
		var src, note *string
		if err := d.DB.QueryRow(ctx, `SELECT ref_source, ref_note FROM models_catalog WHERE model_code = $1`, code).Scan(&src, &note); err != nil {
			t.Fatal(err)
		}
		got := ""
		if src != nil {
			got = *src
		}
		if got != w || note == nil || *note != raw[code] {
			t.Errorf("%s: source %q note %v", code, got, note)
		}
		if err := CheckRefLabel(got); err != nil {
			t.Errorf("%s: migrated label fails check: %v", code, err)
		}
	}
}
