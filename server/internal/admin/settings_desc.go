package admin

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"speedtoken/server/internal/platform/formal"
	"speedtoken/server/internal/report"
)

// settingDescriptions 是设置项给管理端看的正式说明，优先于原文经 formal.Clean 的结果。
//
// 原文（system_settings.description）仍存库；分组、中文名、是否需要复核、自动化归类不再按原文判断，统一登记在
// settings_registry.go。原文里有键名、内部单位（ppm、微元）、实现细节或口语的项在这里逐条写正式说明：比例按 %（编辑框按 % 显示），
// 金额类保留「X 元」（前端据此按元显示与填写）。自动处理开关的说明写成「……；关闭后……」，面板按「关闭后」拆成两行。
var settingDescriptions = map[string]string{
	// 审核与准入
	"ip_count_max":              "过去一小时内同一 Key 成功调用的不同来源 IP 数超过此值时通知该 Key 的持有人，0 表示关闭来源检查。",
	"key_spike_rpm":             "近 10 分钟消费同时超过金额与倍数门槛时，临时限制该 Key 每分钟的请求数，1 小时后自动结束。平台和用户设置继续生效，取最小值。设为 0 关闭临时限速。对同一事件重复扫描不会延长时间。",
	"key_4xx_min_requests":      "单个 Key 最近 10 分钟的请求数达到此值且 4xx 响应占比超过 90% 时，仅向运营告警，不限速或停用。默认 100 次，可调整，设为 0 关闭。",
	"key_ip_spike_pause":        "来源 IP 数超限且近 10 分钟消费同时达到突增条件时暂停该 Key，买家核对后可重新启用。关闭时不因两项叠加暂停，临时限速仍按独立设置执行。",
	"new_device_verification":   "开启前需开通短信。首次在该设备登录的 24 小时内，创建 API Key（含快速接入和首次开通体验页）、绑定、更改或解绑通知邮箱都要通过已绑定手机号验证。无法识别设备时按新设备处理。",
	"reg_per_ip":                "同一 IP 过去 24 小时可成功注册的账号数，0 表示不限制。与体验额度领取次数分别计算。",
	"listing_audit_ratio_ppm":   "免审上架事后抽查比例。",
	"listing_new_seller_days":   "开通未满该天数的卖家：免审上架全部抽查（100%，不按比例），身份抽检加密至每 2 小时一次，抽查完成前对账单不自动锁定。",
	"suspect_review_min_amount": "有成交的疑似关联账户，成交金额达到该值才进「疑似关联待确认」；低于该值的只记录、不占待办。0 表示全部进待办。",
	"approval_single_admin":     "开启后，同一管理员可发起并复核，操作均记入审计日志；关闭后发起人与复核人须为不同人员。增加管理员后建议关闭。",

	// 余额与充值
	"min_balance":                  "可用余额低于该值时拒绝调用（默认 0.01 元）。",
	"offline_payee":                "买家对公转账的平台收款账户：户名、开户行、账号；任一项为空时提示联系平台财务。",
	"playground_hourly_limit":      "每位买家每小时在线体验调用次数上限（对比模式每栏计一次，按正常价格计费）；设为 0 不限。",
	"income_auto_transfer_enabled": "卖家「余额不足时自动转入」功能的平台总开关；卖家在「收入与结算 › 转入记录」中自行开启并设置阈值、每次金额与每日上限。",

	// 退款
	"refund_auto_daily_total": "充值退款自动退款的全平台每日合计上限（默认 2 万元），超出后当日其余申请转人工处理。",
	"refund_frequent_30d":     "退款审核中「近 30 天退款次数」超过该值时标橙提示（仅提示，不影响重点审核规则）。",

	// 观察期、对账单与结算
	"statement_generate_hour":        "「对账单生成日」当天北京时间几点后出单（在日对账与观察期届满处理之后）。",
	"hold_days_max":                  "观察期上限天数。调大前须先相应延长用量与计量记录的保留期。",
	"settle_auto_daily_total":        "结算申请自动初审的全平台每日合计上限（默认 50 万元），超出后当日其余申请转人工处理。",
	"concentration_clear_days":       "引用人工放行结论的有效天数。",
	"concentration_clear_single_ppm": "沿用人工放行结论时，本笔金额与原放行金额之比的上限（150% 即 1.5 倍）。",
	"concentration_clear_total_ppm":  "沿用同一放行结论时，累计金额与原放行金额之比的上限（300% 即 3 倍）。",
	"platform_invoice_info":          "卖家向平台开票所用的平台开票信息：名称、纳税人识别号、地址电话、开户行及账号；任一项为空时提示联系平台财务。",
	"bank_format_payout":             "网银批量代发文件的列定义：序号、收款户名、收款账号、开户行、账户类型、金额与用途；银行格式确定后按银行模板调整列名与顺序。",

	// 风控

	// 价格与挂牌
	"cap_grace_days":         "挂牌价高于新限价上限时的宽限天数，超期自动暂停。",
	"default_listing_rpm":    "卖家未填写时，挂牌默认的每分钟请求数上限。",
	"default_listing_tpm":    "卖家未填写时，挂牌默认的每分钟 token 数上限。",
	"price_change_daily_max": "每个挂牌每 24 小时改价次数上限。",

	// 上游平台成本同步（价格与挂牌）
	"upstream_sync_interval_sec":        "每个分组 Key 读取上游倍率与用量的间隔（秒），另加不超过 10% 的随机偏移。",
	"upstream_follow_down_stable_sec":   "自动跟随降价前，新的上游成本需连续保持不变的时长（秒）。",
	"upstream_follow_down_stable_reads": "自动跟随降价前，需连续读到相同上游倍率的次数。",
	"upstream_loss_alert_margin_ppm":    "按近 24 小时用量加权的净利润率低于该比例时提醒卖家（默认 2%）。",
	"upstream_loss_pause_ratio_ppm":     "卖家开启「亏损时暂停挂牌」后，加权净收入低于加权成本的该比例时暂停挂牌（默认 95%）。",
	"upstream_resume_ratio_ppm":         "因上游成本暂停的挂牌，加权净收入不低于最新成本的该比例、且下一评估窗口仍满足时自动恢复（默认 102%）。",

	// 检测与质量
	"auto_retest_backoff":            "挂牌暂停后自动重测的时间间隔（自暂停起算），之后每天重测一次，直至达到「暂停自动下架天数」后下架。",
	"verify_daily_max":               "每个挂牌每 24 小时卖家可申请重新验真的次数。",
	"self_test_daily_max":            "每个挂牌每日卖家自测次数。",
	"probe_daily_budget":             "每个挂牌每日检测费用上限（默认 20 元）。",
	"fingerprint_daily":              "每个挂牌每日身份抽检次数。",
	"fingerprint_weights":            "身份可疑度各项指标的权重（0–100），上线后按实际数据校准。",
	"tokenizer_tolerance_ppm":        "分词特征与基线的允许偏差（且至少 2 token）。",
	"tool_ok_min_calls":              "近 7 天买家请求返回的工具调用数达到该值，才展示工具调用正确率、才参与带工具请求的路由降位。",
	"tool_ok_demote_ppm":             "工具调用正确率低于该值且样本量够的挂牌，带工具的请求把它排到最后（其余挂牌都失败才用）。",
	"tool_ok_stable_ppm":             "工具调用正确率不低于该值且样本量够的挂牌，报价表可按「工具调用稳定」筛选。",
	"low_success_pause_ppm":          "近 24 小时成功率低于该值且样本量达到「质量列最少样本数」时，自动暂停挂牌。",
	"verify_channel_wait_minutes":    "验真准备的超时时间（分钟），超时记为出错，不出结论。",
	"verify_long_context_max_tokens": "长上下文检测单次最多发送的 token 数（受「单次验真 token 上限」约束）。",
	"verify_rate_probe_seconds":      "限速检测持续秒数（按声明的每分钟请求数的 50% 发送）。",

	// 计量与对账
	"metering_sum_pause_ppm":          "近 24 小时上游计量合计高于平台计数超过该比例时，自动暂停挂牌。",
	"reconcile_gap_pause_days":        "网关成功记录多于引擎消费记录、连续达到该天数时，自动暂停挂牌。",
	"usage_tolerance_ratio_extra_ppm": "按比例估算计数的模型，在计量容差基础上另加的比例。",
	"meter_uncalibrated_share_ppm":    "请求中未经校准的内容折合 token 占比超过该值时，该侧平台计数仅作记录，不用于计费；修改后须在「模型与价格」中重新校准方可生效。",
	"recon_tolerance_ppm":             "对账金额容差比例。",

	// 附加内容计费
	"overhead_buyer_check_min_samples": "买家承担附加量的挂牌，观测样本少于该值时不做整体核对。",
	"overhead_increase_pause_ppm":      "附加量实测高于基线超过该比例，且超出量大于「附加量变大绝对下限」时，自动暂停挂牌。",
	"overhead_ref_request_tokens":      "把挂牌每次请求的固定成本折入综合单价时，按此请求规模（token）计算。",
	"overhead_unstable_abs":            "附加量波动（最大值减最小值）不小于该值与「附加量不固定比例」对应量中的较大者时，判定附加量不固定。",

	// 争议
	"dispute_auto_refund_daily_total": "争议自动退款的全平台每日合计上限（默认 2,000 元），超出后当日其余争议转人工处理。",

	// 接口限制
	"key_try_hourly_limit": "每位买家每小时可使用「立即试调」的次数，按正常价格计费。",

	// 平台采购
	"po_deposit_relay":   "采购含中转类挂牌且有预付时要求保证金。",
	"po_platform_seller": "平台采购挂牌所属的平台卖家账号；为空时使用唯一的自营卖家。",

	// 卖家等级与可信报告
	"seller_grade_watch_weight_ppm": "卖家等级为「观察」时，挂牌路由权重的折算比例（默认 50%），每 5 分钟生效。",

	// 会计与开票
	"acct_output_vat_rate_ppm": "月末计提销项税使用的税率；设为 0 时不计提。平台佣金与自营收入暂按同一税率。",
	"buyer_invoice_enabled":    "开启后买家可在月度账单上一键申请开票（开具仍由财务办理）；关闭时账单照常每月生成，需要发票的买家通过站内信联系平台。默认关闭，买家开票口径确认后开启。",

	// 自动处理通用
	"auto_repeat_window_days": "同一对象在该天数内被同类规则自动处理达到「反复出现次数上限」后，下一次转人工处理。",

	// 通知
	"staff_notify_webhook": "员工通知同步推送的群机器人（企业微信、钉钉或飞书，仅支持官方机器人地址，地址为空不推送）；钉钉、飞书的加签密钥在服务器配置中设置。推送超时 5 秒，失败自动重试。",

	// 运营主体与协议
	"operator_entity": "境内站唯一的签约方、收款方与开票方，用于协议正文、对账单与账单抬头、平台开票信息；须为境内登记主体。" +
		"修改仅对之后登记的协议版本生效，须登记新版本协议并按平台规则提前公示（一般 7 日，涉及收费等 15 日）。",
	"agreement_clauses": "协议正文引用的补充条款：AI 生成内容标识、涉税信息报送告知、敏感个人信息说明与内容安全说明。" +
		"修改仅对之后登记的协议版本生效，须登记新版本协议并按平台规则提前公示（一般 7 日，涉及收费等 15 日）。",

	// 内容安全
	"content_safety_enabled":              "内容安全检查总开关：开启时检查各对话接口的输入与输出；关闭须经复核。",
	"content_safety_output_enabled":       "输出内容检查开关（流式与非流式）；关闭须经复核。",
	"content_safety_fail_mode":            "审核服务出错或超时的处理方式：输入拦截、输出放行并告警（默认）/ 全部拦截 / 全部放行并告警。",
	"content_safety_image_policy":         "请求含图片或文件时的处理方式：仅检查文本（默认）/ 直接拒绝。",
	"content_safety_guard_mode":           "阿里云 AI 安全护栏的启用方式（按次计费）：关闭（仅用平台敏感词库，默认）/ 抽检（按比例抽检，近期命中过的用户全量检查）/ 全量；未接入护栏时只能关闭。",
	"content_safety_guard_sample_percent": "抽检模式下送护栏检查的请求比例（%），同一请求的抽检结果固定。",
	"content_safety_guard_watch_days":     "近若干天内有过命中记录的用户，护栏开启时全部送检；设为 0 不设重点用户。",
	"content_safety_repeat_max":           "同一用户在统计窗口内命中达到该次数时，生成高等级风控事件，须人工处理。",
	"content_safety_qps_limit":            "全平台每秒送检次数上限（须低于服务商限额 50 次 / 秒）；超出时按「审核服务异常时的处理策略」处理。",
	"content_safety_input_max_chars":      "单次请求送检的字数上限（不含已检查过的部分）；超出时优先检查最新消息。",

	// 渠道（在「系统设置 › 渠道」中编辑）
	"channel_sms":            "短信（阿里云），用于注册、验证码登录与找回密码；启用后优先于服务器配置，密钥加密存储。在「系统设置 › 渠道」中编辑。",
	"channel_wechat_pay":     "微信支付；启用后优先于服务器配置，商户私钥、APIv3 密钥与微信支付公钥加密存储。在「系统设置 › 渠道」中编辑。",
	"channel_alipay_certify": "支付宝身份验证（个人实名刷脸）：复用「支付宝」的应用与证书，只有开关与跳回页面。在「系统设置 › 渠道」中编辑。",
	"channel_alipay":         "支付宝（证书模式）；启用后优先于服务器配置，应用私钥与证书加密存储。在「系统设置 › 渠道」中编辑。",
	"channel_robots":         "监控告警与员工通知推送的值班群、财务群机器人；机器人地址与加签密钥加密存储。在「系统设置 › 渠道」中编辑。",
	"channel_email":          "邮件推送（阿里云）；启用后优先于服务器配置，密钥加密存储。在「系统设置 › 渠道」中编辑。",
	"channel_moderation":     "阿里云 AI 安全护栏接入；启用后优先于服务器配置。护栏启用方式在「风控与安全 › 内容安全」中设置，默认关闭。",
	"site_info":              "页脚公示的站点信息：ICP 备案号、公安联网备案号、增值电信业务经营许可证号、营业执照亮照链接、投诉联系方式与规则中心链接。",
}

// settingDescription 返回设置项给管理端看的说明：登记了正式说明的用正式说明，否则用原文经 formal.Clean 的结果。
func settingDescription(key, raw string) string {
	if d, ok := settingDescriptions[key]; ok {
		return d
	}
	return formal.Clean(raw)
}

func init() {
	report.SettingText.Label = func(key string) string { return settingLabelOf(key) }
	report.SettingText.Value = settingValueText
}

// settingEnumLabels 是枚举类文本项各取值的中文名（与前端 SETTING_ENUMS 一致）。
var settingEnumLabels = map[string]map[string]string{
	"content_safety_fail_mode":    {"closed_input_open_output": "输入拦截、输出放行并告警", "closed": "全部拦截", "open": "全部放行并告警"},
	"content_safety_image_policy": {"allow_unchecked": "仅检查文本", "reject": "直接拒绝"},
	"content_safety_guard_mode":   {"off": "关闭", "sample": "抽检", "always": "全量"},
}

// notMoneyRe、moneyDescRe 与前端 utils/settings-format.ts 的 NOT_MONEY、MONEY_DESC 同口径：说明里写了金额的整数项按元显示。
var (
	notMoneyRe  = regexp.MustCompile(`_(days|day|hours|hour|minutes|seconds|ms|mb|kb|n|count|max_days|workdays|samples|tokens|abs|floor|limit|rpm|tpm|ppm)$`)
	moneyDescRe = regexp.MustCompile(`微元|\d[\d,]*(\.\d+)?\s*万?元`)
)

// settingValueText 是设置值给人看的写法（与前端 showSetting 同口径）：开关显示开启 / 关闭，比例按 %，金额按元，其余原样。
func settingValueText(key, desc string, v json.RawMessage) string {
	var x any
	if err := json.Unmarshal(v, &x); err != nil || x == nil {
		return "—"
	}
	switch t := x.(type) {
	case bool:
		if t {
			return "开启"
		}
		return "关闭"
	case float64:
		if strings.HasSuffix(key, "_ppm") {
			return strconv.FormatFloat(t/10_000, 'f', -1, 64) + "%"
		}
		if t == float64(int64(t)) && int64(t) >= 10_000 && int64(t)%10_000 == 0 && !notMoneyRe.MatchString(key) &&
			moneyDescRe.MatchString(settingDescription(key, desc)) {
			return "¥" + strconv.FormatFloat(t/1_000_000, 'f', -1, 64)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case string:
		if l, ok := settingEnumLabels[key][t]; ok {
			return l
		}
		if t == "" {
			return "（空）"
		}
		return t
	}
	return string(v)
}
