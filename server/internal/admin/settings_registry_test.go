package admin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/settings"
)

// 设置登记表与迁移一致。迁移跑完后库里有、登记表里没有的键直接报错；登记表里有、库里没有的键是过期登记；
// 登记的默认值必须与迁移写入的 default_value 一致。
func TestSettingRegistryMatchesMigrations(t *testing.T) {
	pool := dbtest.New(t)
	rows, err := pool.Query(context.Background(), `SELECT key, default_value IS NULL, COALESCE(default_value, value)::text FROM system_settings`)
	if err != nil {
		t.Fatal(err)
	}
	inDB := map[string]string{}
	for rows.Next() {
		var k, def string
		var null bool
		if err := rows.Scan(&k, &null, &def); err != nil {
			t.Fatal(err)
		}
		if null {
			t.Errorf("%s 迁移没写 default_value", k)
		}
		inDB[k] = def
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(inDB) == 0 {
		t.Fatal("system_settings 为空")
	}
	for k, def := range inDB {
		s, ok := settingSpecs[k]
		if !ok {
			t.Errorf("系统设置 %s 在迁移里有、登记表 settings_registry.go 里没有：新增设置项须同时登记（默认值、分组、中文名、是否复核、取值范围）", k)
			continue
		}
		if !jsonEqual([]byte(s.Default), []byte(def)) {
			t.Errorf("%s 登记的默认值 %s 与迁移写入的 default_value %s 不一致", k, s.Default, def)
		}
	}
	for _, s := range settingRegistry {
		if _, ok := inDB[s.Key]; !ok {
			t.Errorf("登记表里的 %s 在迁移跑完后的 system_settings 里不存在（键已删除就从登记表去掉）", s.Key)
		}
	}
}

// 登记表本身的约束（不连库）：键不重复、默认值是合法 JSON、分组在 settingGroups 里、中文名非空、
// 取值范围与枚举只用在对应类型上、默认值落在取值范围内。
func TestSettingRegistryWellFormed(t *testing.T) {
	groups := map[string]bool{}
	for _, g := range settingGroups {
		groups[g.Code] = true
	}
	seen := map[string]bool{}
	for _, s := range settingRegistry {
		if seen[s.Key] {
			t.Errorf("%s 重复登记", s.Key)
		}
		seen[s.Key] = true
		if !json.Valid([]byte(s.Default)) {
			t.Errorf("%s 默认值不是合法 JSON：%s", s.Key, s.Default)
		}
		if !groups[s.Group] || s.Group == "other" {
			t.Errorf("%s 分组 %q 不在 settingGroups 里（或归到了「其他」）", s.Key, s.Group)
		}
		if strings.TrimSpace(s.Label) == "" {
			t.Errorf("%s 没有中文名", s.Key)
		}
		kind := jsonKind([]byte(s.Default))
		if s.Range != nil {
			if kind != "int" {
				t.Errorf("%s 不是整数项却登记了取值范围", s.Key)
			} else if _, err := validateSetting(s.Key, []byte(s.Default), []byte(s.Default)); err != nil {
				t.Errorf("%s 默认值不在登记的取值范围内：%v", s.Key, err)
			}
		}
		if len(s.Enum) > 0 {
			if kind != "string" {
				t.Errorf("%s 不是文本项却登记了枚举", s.Key)
			}
			var v string
			_ = json.Unmarshal([]byte(s.Default), &v)
			found := false
			for _, e := range s.Enum {
				found = found || e == v
			}
			if !found {
				t.Errorf("%s 默认值 %q 不在枚举 %v 里", s.Key, v, s.Enum)
			}
		}
		if s.Code != "" && !s.Auto {
			t.Errorf("%s 写了方案编号却没标自动化", s.Key)
		}
	}
	// 渠道配置的分组与 chancfg.Specs 一致（只读展示在对应分组下）
	for _, sp := range chancfg.Specs {
		if s := settingSpecs[sp.SettingsKey]; s == nil || s.Group != sp.Group {
			t.Errorf("渠道 %s 的设置 %s 分组应为 %s", sp.Code, sp.SettingsKey, sp.Group)
		}
		if _, ok := readOnlyKeys[sp.SettingsKey]; !ok {
			t.Errorf("渠道设置 %s 应只读", sp.SettingsKey)
		}
	}
	// 资金类单日熔断额是自动化参数、且要复核
	for _, k := range automation.BreakerCapKeys {
		if s := settingSpecs[k]; s == nil || !s.Auto || !s.Review {
			t.Errorf("熔断额 %s 应登记为自动化参数且需复核", k)
		}
	}
	for _, k := range settings.ContentSafetyKeys {
		if settingSpecs[k] == nil {
			t.Errorf("内容安全设置 %s 没登记", k)
		}
	}
	// 正式说明只给登记过的键写
	for k := range settingDescriptions {
		if settingSpecs[k] == nil {
			t.Errorf("settings_desc.go 的 %s 不在登记表里", k)
		}
	}
	for k := range settingEnumLabels {
		if settingSpecs[k] == nil {
			t.Errorf("%s 有枚举中文名却不在登记表里", k)
		} else if len(settingSpecs[k].Enum) == 0 {
			t.Errorf("%s 有枚举中文名却没登记枚举", k)
		}
	}
}
