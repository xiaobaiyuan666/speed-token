package admin

// 系统设置按业务分组、中文名称（键名放次要位置）展示。
//
// 每个键的分组、中文名、是否算「自动化」参数都登记在 settings_registry.go；这里只放分组的展示顺序、
// 按登记表取值的函数和校验提示用的叫法。不再按键名前缀或说明文字推断。

import (
	"strconv"
	"strings"
)

// settingGroup 是一个业务分组。
type settingGroup struct {
	Code  string `json:"code"`
	Title string `json:"title"`
}

// settingGroups 是分组的展示顺序。
var settingGroups = []settingGroup{
	{"access", "审核与准入"},
	{"recharge", "余额与充值"},
	{"refund", "退款"},
	{"settle", "观察期、对账单与结算"},
	{"risk", "风控"},
	{"listing", "价格与挂牌"},
	{"verify", "检测与质量"},
	{"metering", "计量与对账"},
	{"overhead", "附加内容计费"},
	{"dispute", "争议"},
	{"gateway", "接口限制"},
	{"procurement", "平台采购"},
	{"trust", "卖家等级与可信报告"},
	{"accounting", "会计与开票"},
	{"automation", "自动处理通用"},
	{"notify", "通知"},
	{"legal", "运营主体与协议"},
	{"content_safety", "内容安全"},
	{"approval", "审批与模块"}, // 加功能模块
	// 渠道与告警在后台配置（编辑在「渠道与站点」页签，这里只读展示）
	{"sms", "短信"},
	{"pay_online", "在线支付"},
	{"alert", "告警通知"},
	{"site", "站点信息"},
	{"guard", "内容安全护栏"},
	{"email", "邮件"},
	{"other", "其他"},
}

// settingGroupOf 返回键所属的业务分组（登记表；没登记的归「其他」）。
func settingGroupOf(key string) string {
	if s, ok := settingSpecs[key]; ok {
		return s.Group
	}
	return "other"
}

// settingLabelOf 返回中文名（登记表；没登记的用键名）。
func settingLabelOf(key string) string {
	if l := settingLabels[key]; l != "" {
		return l
	}
	return key
}

// settingName 是校验提示里设置项的叫法：「中文名」（去掉名称末尾的括注，如「可退款期限（天）」→「可退款期限」）。
// 提示面向后台使用者，不出现键名；没登记中文名的键统一叫「该设置项」。
func settingName(key string) string {
	l, ok := settingLabels[key]
	if !ok || l == "" {
		return "该设置项"
	}
	if i := strings.Index(l, "（"); i > 0 && strings.HasSuffix(l, "）") {
		l = l[:i]
	}
	return "「" + l + "」"
}

// kindName 是 jsonKind 的中文叫法。
func kindName(kind string) string {
	switch kind {
	case "bool":
		return "开关（开或关）"
	case "int":
		return "整数"
	case "number":
		return "数字"
	case "string":
		return "文本"
	case "array":
		return "列表"
	case "object":
		return "结构化配置"
	}
	return "正确的格式"
}

// rangeText 是整数取值范围的提示：比例类（*_ppm）按百分比写，其余写原数；上限为「不限」时只写下限。
func rangeText(key string, r intRule) string {
	if strings.HasSuffix(key, "_ppm") {
		pct := func(v int64) string { return strconv.FormatFloat(float64(v)/10_000, 'f', -1, 64) + "%" }
		return pct(r.min) + "～" + pct(r.max)
	}
	if r.max >= 1<<62 {
		return "不小于 " + strconv.FormatInt(r.min, 10)
	}
	return strconv.FormatInt(r.min, 10) + "～" + strconv.FormatInt(r.max, 10)
}
