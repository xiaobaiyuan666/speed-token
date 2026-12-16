package admin

// 系统设置登记表：每个系统设置键在这里登记一次——迁移写入的默认值、业务分组、中文名、
// 是否需要另一位超管复核、整数取值范围、枚举取值、是否算「自动化」参数及其方案编号。
//
// 管理端的分组、中文名、复核、校验都从这张表取，不再解析说明文字判断（settings.go、settings_meta.go 只读这张表）。
// 说明文字仍在库里（system_settings.description），给管理端看的正式说明在 settings_desc.go。
//
// 新增设置项：迁移里 INSERT system_settings 的同时在这里加一行；settings_registry_test.go 会核对
//   - 迁移跑完后库里有、登记表里没有的键（直接报错，必须登记）；登记表里有、库里没有的键（登记过期）；
//   - 登记的默认值与迁移写入的 default_value 一致；分组在 settingGroups 里；渠道键的分组与 chancfg.Specs 一致。
//
// 字段：
//   - Default：迁移写入的 default_value（JSON 原文）。只用于核对，运行时的默认值与类型仍以库里的 default_value 为准。
//   - Review：true = 复核类设置，超管发起、另一位超管复核后生效（单管理员模式除外）。
//     需复核的项目包括关键业务开关、直接影响资金流向或双人复核门槛的金额与比例。
//     其余参数超管单人修改、立即生效，同样写审计。
//   - Range：整数项的取值范围；不填时 *_ppm 为 0～1,000,000，其余整数为不小于 0。
//   - Enum：只能取固定几个值的文本项。
//   - Auto / Code：业务规则页「自动化」归类（Code 是方案编号 Z… / T-xx，空 = 通用）。

import "speedtoken/server/internal/platform/settings"

// settingSpec 是一个系统设置键的登记项。
type settingSpec struct {
	Key     string
	Default string
	Group   string
	Label   string
	Review  bool
	Range   *intRule
	Enum    []string
	Auto    bool
	Code    string
}

func rng(min, max int64) *intRule { return &intRule{min, max} }

// settingRegistry 按分组排列（与 settingGroups 的展示顺序一致）。
var settingRegistry = []settingSpec{
	// 审核与准入
	{Key: "accounts_per_identity", Default: `1`, Group: "access", Label: "同一证件可实名账号数", Range: rng(1, 100)},
	{Key: "buy_requires_kyc", Default: `false`, Group: "access", Label: "买入前必须实名", Review: true},
	{Key: "kyc_required_amount", Default: `1000000000`, Group: "access", Label: "未实名累计充值上限", Review: true},
	{Key: "listing_audit_ratio_ppm", Default: `100000`, Group: "access", Label: "免审上架抽查比例", Auto: true, Code: "Z01"},
	{Key: "listing_audit_workdays", Default: `3`, Group: "access", Label: "免审抽查处理期限（工作日）", Auto: true, Code: "Z01"},
	{Key: "listing_new_seller_days", Default: `14`, Group: "access", Label: "新卖家天数", Auto: true, Code: "Z01"},
	{Key: "new_device_verification", Default: `false`, Group: "access", Label: "新设备敏感操作验证", Review: true},
	{Key: "reg_per_ip", Default: `5`, Group: "access", Label: "同一 IP 24 小时注册上限", Range: rng(0, 1_000_000)},
	{Key: "suspect_review_min_amount", Default: `500000000`, Group: "access", Label: "疑似关联待确认金额门槛"},

	// 余额与充值
	{Key: "bank_export_retention_hours", Default: `24`, Group: "recharge", Label: "代发文件保留小时数", Range: rng(1, 720), Auto: true, Code: "Z14"},
	{Key: "bank_format_payout", Default: `{"bom": true, "name": "样例格式（通用 CSV，UTF-8）", "columns": [{"field": "seq", "title": "序号"}, {"field": "name", "title": "收款户名"}, {"field": "account", "title": "收款账号"}, {"field": "bank", "title": "开户行"}, {"field": "kind", "title": "账户类型"}, {"field": "amount", "title": "金额"}, {"field": "memo", "title": "用途"}], "summary": "footer", "amount_unit": "yuan", "summary_title": "合计"}`, Group: "recharge", Label: "代发文件格式", Auto: true, Code: "Z14"},
	{Key: "bank_format_receipt", Default: `{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["用途", "附言"], "name": ["收款户名"], "amount": ["金额", "交易金额"], "serial": ["交易流水号", "流水号"], "status": ["处理结果", "状态"], "account": ["收款账号"], "fail_reason": ["失败原因"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计", "success_values": ["成功", "交易成功", "已成功"]}`, Group: "recharge", Label: "回单 / 代发结果文件格式", Auto: true, Code: "Z14"},
	{Key: "bank_format_statement", Default: `{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["附言", "摘要", "用途"], "name": ["对方户名"], "debit": ["借方金额", "支出金额"], "amount": ["贷方金额", "收入金额", "金额"], "serial": ["交易流水号", "流水号"], "account": ["对方账号"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计"}`, Group: "recharge", Label: "网银流水文件格式", Auto: true, Code: "Z20"},
	{Key: "first_recharge_max", Default: `500000000`, Group: "recharge", Label: "首充上限"},
	{Key: "min_balance", Default: `10000`, Group: "recharge", Label: "最低可用余额", Range: rng(0, 1_000_000_000_000)},
	{Key: "offline_batch_review_max", Default: `50000000000`, Group: "recharge", Label: "对公入账批量复核单笔上限", Review: true},
	{Key: "offline_order_expire_days", Default: `7`, Group: "recharge", Label: "对公订单自动关闭天数", Range: rng(1, 90), Auto: true, Code: "Z20"},
	{Key: "offline_payee", Default: `{"bank": "", "name": "", "account": ""}`, Group: "recharge", Label: "对公收款账户"},
	{Key: "overspend_alert", Default: `5000000`, Group: "recharge", Label: "超支告警阈值"},
	{Key: "recharge_max_online", Default: `5000000000`, Group: "recharge", Label: "在线充值单笔上限"},
	{Key: "recharge_min", Default: `10000000`, Group: "recharge", Label: "充值单笔下限"},
	{Key: "referral_daily_total", Default: `500000000`, Group: "recharge", Label: "邀请奖励每日发放总额上限"},
	{Key: "referral_invitee_reward", Default: `2000000`, Group: "recharge", Label: "被邀请人奖励金额"},
	{Key: "referral_inviter_daily_max", Default: `5`, Group: "recharge", Label: "邀请人每日获奖次数上限"},
	{Key: "referral_inviter_monthly_max", Default: `30`, Group: "recharge", Label: "邀请人每月获奖次数上限"},
	{Key: "referral_inviter_reward", Default: `2000000`, Group: "recharge", Label: "邀请人奖励金额"},
	{Key: "referral_min_recharge", Default: `10000000`, Group: "recharge", Label: "邀请奖励首充门槛"},
	{Key: "trial_credit_amount", Default: `1000000`, Group: "recharge", Label: "新用户体验额度", Review: true},
	{Key: "trial_credit_daily_total", Default: `300000000`, Group: "recharge", Label: "体验额度每日发放总额上限", Review: true},
	{Key: "trial_credit_ip_daily", Default: `3`, Group: "recharge", Label: "同一 IP 每日领取体验额度次数"},

	// 退款
	{Key: "refund_auto_daily_total", Default: `20000000000`, Group: "refund", Label: "自动退款单日限额", Review: true, Auto: true},
	{Key: "refund_auto_max", Default: `500000000`, Group: "refund", Label: "自动退款单笔上限", Auto: true, Code: "Z16"},
	{Key: "refund_count_max", Default: `3`, Group: "refund", Label: "单笔订单最多退款次数", Range: rng(0, 100)},
	{Key: "refund_fast_hours", Default: `24`, Group: "refund", Label: "快速退款时限（小时）"},
	{Key: "refund_frequent_30d", Default: `3`, Group: "refund", Label: "近 30 天退款次数标橙阈值", Range: rng(0, 100)},
	{Key: "refund_window_days", Default: `360`, Group: "refund", Label: "可退款期限（天）"},

	// 观察期、对账单与结算
	{Key: "concentration_clear_days", Default: `35`, Group: "settle", Label: "放行结论有效天数", Review: true, Range: rng(1, 90), Auto: true, Code: "Z15"},
	{Key: "concentration_clear_single_ppm", Default: `1500000`, Group: "settle", Label: "单笔不超过原放行金额的倍数", Review: true, Range: rng(0, 10_000_000), Auto: true, Code: "Z15"},
	{Key: "concentration_clear_total_ppm", Default: `3000000`, Group: "settle", Label: "累计不超过原放行金额的倍数", Review: true, Range: rng(0, 20_000_000), Auto: true, Code: "Z15"},
	{Key: "concentration_min_amount", Default: `1000000000`, Group: "settle", Label: "集中度检查金额门槛", Review: true},
	{Key: "debt_writeoff_days", Default: `90`, Group: "settle", Label: "欠款核销天数"},
	{Key: "deposit_refund_days", Default: `30`, Group: "settle", Label: "保证金退还等待天数"},
	{Key: "hold_days_default", Default: `8`, Group: "settle", Label: "观察期默认天数", Range: rng(8, 365)},
	{Key: "hold_days_max", Default: `15`, Group: "settle", Label: "观察期上限天数", Review: true, Range: rng(8, 365)},
	{Key: "income_auto_transfer_enabled", Default: `true`, Group: "settle", Label: "卖出收入自动转入余额（总开关）", Auto: true},
	{Key: "income_transfer_daily_max", Default: `5000000000`, Group: "settle", Label: "收入转余额单日上限", Review: true},
	{Key: "income_transfer_min", Default: `1000000`, Group: "settle", Label: "收入转余额单笔下限"},
	{Key: "individual_settlement_enabled", Default: `false`, Group: "settle", Label: "个人卖家可申请结算", Review: true},
	{Key: "payout_account_cooldown_days", Default: `3`, Group: "settle", Label: "收款账户修改冷却期"},
	{Key: "platform_invoice_info", Default: `{"name": "", "tax_no": "", "bank_account": "", "address_phone": ""}`, Group: "settle", Label: "平台开票信息"},
	{Key: "rebate_days", Default: `90`, Group: "settle", Label: "服务费返还期限（天）", Review: true},
	{Key: "rebate_gmv_cap", Default: `200000000000`, Group: "settle", Label: "服务费返还成交额上限", Review: true},
	{Key: "settle_auto_daily_total", Default: `500000000000`, Group: "settle", Label: "结算自动初审单日限额", Review: true, Auto: true},
	{Key: "settle_invoice_timeout_days", Default: `30`, Group: "settle", Label: "结算未开票自动取消天数"},
	{Key: "settle_min", Default: `100000000`, Group: "settle", Label: "结算申请最低金额"},
	{Key: "settle_review_threshold", Default: `50000000000`, Group: "settle", Label: "结算超管复核门槛", Review: true},
	{Key: "statement_day", Default: `10`, Group: "settle", Label: "对账单生成日", Range: rng(1, 28)},
	{Key: "statement_deemed_agreement_version", Default: `""`, Group: "settle", Label: "视为确认条款所在协议版本", Auto: true, Code: "Z09"},
	{Key: "statement_deemed_confirm_days", Default: `7`, Group: "settle", Label: "视为确认天数", Range: rng(3, 60), Auto: true, Code: "Z09"},
	{Key: "statement_generate_hour", Default: `2`, Group: "settle", Label: "对账单出单时刻"},
	{Key: "statement_late_dispute_workdays", Default: `5`, Group: "settle", Label: "视为确认后可提异议（工作日）", Range: rng(1, 30), Auto: true, Code: "Z09"},

	// 风控
	{Key: "buyer_concentration_max_ppm", Default: `500000`, Group: "risk", Label: "单一买家占比上限", Review: true},
	{Key: "dns_change_alert", Default: `5`, Group: "risk", Label: "解析地址变更告警次数"},
	{Key: "ip_count_max", Default: `20`, Group: "risk", Label: "单 Key 每小时 IP 数上限", Range: rng(0, 1000000)},
	{Key: "key_4xx_min_requests", Default: `100`, Group: "risk", Label: "单 Key 客户端错误率告警最低请求数", Range: rng(0, 100000000)},
	{Key: "key_ip_spike_pause", Default: `false`, Group: "risk", Label: "来源异常且消费突增时暂停 Key", Review: true},
	{Key: "key_spike_rpm", Default: `0`, Group: "risk", Label: "消费突增时每分钟请求数上限", Range: rng(0, 100000), Review: true},
	{Key: "spike_min", Default: `20000000`, Group: "risk", Label: "Key 用量突增最低金额"},
	{Key: "spike_ratio", Default: `10`, Group: "risk", Label: "Key 用量突增倍数"},
	{Key: "top3_concentration_max_ppm", Default: `800000`, Group: "risk", Label: "前三买家占比上限", Review: true},

	// 价格与挂牌
	{Key: "allowed_ports", Default: `[443]`, Group: "listing", Label: "允许的接口端口"},
	{Key: "cap_grace_days", Default: `7`, Group: "listing", Label: "超限价宽限天数", Review: true},
	{Key: "composite_price_weights", Default: `{"in": 3, "out": 1}`, Group: "listing", Label: "综合单价权重"},
	{Key: "default_listing_rpm", Default: `60`, Group: "listing", Label: "默认每分钟请求数", Range: rng(1, 1_000_000)},
	{Key: "default_listing_tpm", Default: `200000`, Group: "listing", Label: "默认每分钟 token 数", Range: rng(1, 1_000_000_000)},
	{Key: "fx_update_threshold_ppm", Default: `20000`, Group: "listing", Label: "汇率波动更新阈值"},
	{Key: "low_price_watch_days", Default: `14`, Group: "listing", Label: "低价观察期天数"},
	{Key: "new_listing_days", Default: `14`, Group: "listing", Label: "新挂牌扶持期"},
	{Key: "new_listing_share_cap_ppm", Default: `100000`, Group: "listing", Label: "新挂牌流量份额上限"},
	{Key: "pause_max_days", Default: `30`, Group: "listing", Label: "暂停自动下架天数", Range: rng(1, 365)},
	{Key: "price_change_daily_max", Default: `3`, Group: "listing", Label: "每日改价次数上限"},
	{Key: "price_raise_notice_hours", Default: `72`, Group: "listing", Label: "涨价生效等待（小时）"},
	{Key: "pricing_featured_count", Default: `6`, Group: "listing", Label: "实时价格页展示模型数"},
	{Key: "suspicious_discount_ppm", Default: `500000`, Group: "listing", Label: "可疑低价比例"},
	{Key: "upstream_follow_down_stable_reads", Default: `12`, Group: "listing", Label: "跟随降价稳定读取次数"},
	{Key: "upstream_follow_down_stable_sec", Default: `21600`, Group: "listing", Label: "跟随降价稳定时长（秒）"},
	{Key: "upstream_loss_alert_margin_ppm", Default: `20000`, Group: "listing", Label: "亏损提醒利润率线"},
	{Key: "upstream_loss_pause_ratio_ppm", Default: `950000`, Group: "listing", Label: "亏损暂停比例"},
	{Key: "upstream_resume_ratio_ppm", Default: `1020000`, Group: "listing", Label: "恢复售卖比例"},
	{Key: "upstream_sync_interval_sec", Default: `1800`, Group: "listing", Label: "上游倍率读取间隔（秒）"},

	// 检测与质量
	{Key: "auto_retest_backoff", Default: `"30m,2h,6h,24h"`, Group: "verify", Label: "自动重测节奏", Auto: true, Code: "Z02"},
	{Key: "fingerprint_daily", Default: `2`, Group: "verify", Label: "每日身份抽检次数"},
	{Key: "fingerprint_weights", Default: `{"V5": 30, "V6": 25, "V10": 15, "V14": 10, "V15": 20}`, Group: "verify", Label: "身份可疑度权重"},
	{Key: "low_success_pause_ppm", Default: `800000`, Group: "verify", Label: "低成功率暂停阈值"},
	{Key: "market_min_samples", Default: `50`, Group: "verify", Label: "质量列最少样本数"},
	{Key: "probe_daily_budget", Default: `20000000`, Group: "verify", Label: "每日检测费用上限", Review: true},
	{Key: "self_test_daily_max", Default: `20`, Group: "verify", Label: "每日自测次数", Range: rng(0, 1000)},
	{Key: "speed_outlier_ratio_ppm", Default: `2000000`, Group: "verify", Label: "输出速度异常倍数"},
	{Key: "tool_ok_demote_ppm", Default: `970000`, Group: "verify", Label: "工具调用路由降位线", Range: rng(0, 1000000)},
	{Key: "tool_ok_min_calls", Default: `50`, Group: "verify", Label: "工具调用最少样本数", Range: rng(1, 1000000)},
	{Key: "tool_ok_stable_ppm", Default: `995000`, Group: "verify", Label: "工具调用稳定线", Range: rng(0, 1000000)},
	{Key: "tokenizer_tolerance_ppm", Default: `30000`, Group: "verify", Label: "分词特征允许偏差"},
	{Key: "ttft_max_ms", Default: `10000`, Group: "verify", Label: "首字延迟上限（毫秒）"},
	{Key: "verify_channel_wait_minutes", Default: `15`, Group: "verify", Label: "验真准备超时（分钟）"},
	{Key: "verify_daily_max", Default: `3`, Group: "verify", Label: "每日重新验真次数", Range: rng(1, 1000)},
	{Key: "verify_full_interval_days", Default: `30`, Group: "verify", Label: "全量复验间隔（天）"},
	{Key: "verify_id_uniqueness_n", Default: `5`, Group: "verify", Label: "响应 ID 唯一性调用次数"},
	{Key: "verify_liveness_minutes", Default: `5`, Group: "verify", Label: "连通性检查间隔（分钟）"},
	{Key: "verify_long_context_max_tokens", Default: `120000`, Group: "verify", Label: "长上下文单次 token 上限"},
	{Key: "verify_rate_probe_seconds", Default: `30`, Group: "verify", Label: "限速探测秒数"},
	{Key: "verify_retest_max_minutes", Default: `120`, Group: "verify", Label: "复检截止时间（分钟）"},
	{Key: "verify_token_budget", Default: `200000`, Group: "verify", Label: "单次验真 token 上限", Review: true},

	// 计量与对账
	{Key: "estimated_usage_max_ppm", Default: `50000`, Group: "metering", Label: "估算计费占比上限"},
	{Key: "meter_uncalibrated_share_ppm", Default: `100000`, Group: "metering", Label: "未校准内容占比上限"},
	{Key: "metering_mismatch_pause_ppm", Default: `100000`, Group: "metering", Label: "计量偏差暂停阈值"},
	{Key: "metering_mismatch_warn_ppm", Default: `20000`, Group: "metering", Label: "计量偏差降权阈值"},
	{Key: "metering_sum_pause_ppm", Default: `50000`, Group: "metering", Label: "上游计量偏高暂停阈值"},
	{Key: "recon_tolerance_ppm", Default: `100`, Group: "metering", Label: "对账金额容差"},
	{Key: "reconcile_gap_min", Default: `1`, Group: "metering", Label: "对账缺行计数下限"},
	{Key: "reconcile_gap_pause_days", Default: `2`, Group: "metering", Label: "对账缺行暂停天数"},
	{Key: "reconcile_tolerance_daily_total", Default: `1000000`, Group: "metering", Label: "容差关闭单日上限", Review: true, Auto: true, Code: "Z27"},
	{Key: "usage_abs_floor", Default: `50`, Group: "metering", Label: "偏差判定 token 下限"},
	{Key: "usage_tolerance_in_ppm", Default: `50000`, Group: "metering", Label: "输入 token 高报容差", Review: true},
	{Key: "usage_tolerance_out_ppm", Default: `100000`, Group: "metering", Label: "输出 token 高报容差", Review: true},
	{Key: "usage_tolerance_ratio_extra_ppm", Default: `50000`, Group: "metering", Label: "按比例估算模型的附加容差", Review: true},

	// 附加内容计费
	{Key: "overhead_buyer_check_min_samples", Default: `20`, Group: "overhead", Label: "买家承担核对最少样本"},
	{Key: "overhead_cache_live_min_samples", Default: `5`, Group: "overhead", Label: "连通性检查样本最少数量"},
	{Key: "overhead_cache_min_samples", Default: `20`, Group: "overhead", Label: "附加缓存最少样本"},
	{Key: "overhead_cache_window_days", Default: `7`, Group: "overhead", Label: "附加缓存统计窗口（天）"},
	{Key: "overhead_increase_abs", Default: `1000`, Group: "overhead", Label: "附加量变大绝对下限"},
	{Key: "overhead_increase_pause_ppm", Default: `200000`, Group: "overhead", Label: "附加量变大暂停比例"},
	{Key: "overhead_min_tokens", Default: `100`, Group: "overhead", Label: "附加量忽略下限"},
	{Key: "overhead_ref_request_tokens", Default: `4000`, Group: "overhead", Label: "固定成本参考请求规模"},
	{Key: "overhead_unstable_abs", Default: `1000`, Group: "overhead", Label: "附加量不固定绝对差"},
	{Key: "overhead_unstable_ppm", Default: `100000`, Group: "overhead", Label: "附加量不固定比例"},

	// 争议
	{Key: "dispute_appeal_workdays", Default: `3`, Group: "dispute", Label: "裁决后可申请复核工作日"},
	{Key: "dispute_auto_refund_appeal_days", Default: `7`, Group: "dispute", Label: "卖家申请复核期限（天）", Auto: true, Code: "Z21"},
	{Key: "dispute_auto_refund_count_30d", Default: `3`, Group: "dispute", Label: "每买家 30 天自动退款次数", Auto: true, Code: "Z21"},
	{Key: "dispute_auto_refund_daily_total", Default: `2000000000`, Group: "dispute", Label: "争议自动退款单日限额", Review: true, Auto: true},
	{Key: "dispute_auto_refund_listing_7d", Default: `5`, Group: "dispute", Label: "每挂牌 7 天自动退款笔数", Auto: true, Code: "Z21"},
	{Key: "dispute_auto_refund_max", Default: `50000000`, Group: "dispute", Label: "争议自动退款单笔上限", Auto: true, Code: "Z21"},
	{Key: "dispute_decide_days", Default: `5`, Group: "dispute", Label: "运营裁决时限（工作日）"},
	{Key: "dispute_offer_hours", Default: `48`, Group: "dispute", Label: "部分退款买家表态期限（小时）", Auto: true, Code: "Z22"},
	{Key: "dispute_reject_alert_ppm", Default: `800000`, Group: "dispute", Label: "争议驳回率告警阈值"},
	{Key: "dispute_reply_hours", Default: `48`, Group: "dispute", Label: "卖家回应时限（小时）"},
	{Key: "dispute_window_days", Default: `7`, Group: "dispute", Label: "可发起争议天数", Range: rng(1, 365)},

	// 接口限制
	{Key: "connect_timeout_seconds", Default: `10`, Group: "gateway", Label: "上游建连超时（秒）"},
	{Key: "gateway_ip_rpm", Default: `1200`, Group: "gateway", Label: "单 IP 每分钟请求上限"},
	{Key: "gateway_key_rpm", Default: `600`, Group: "gateway", Label: "单 Key 每分钟请求上限"},
	{Key: "key_retention_days", Default: `7`, Group: "gateway", Label: "Key 删除后元数据保留天数"},
	{Key: "key_try_hourly_limit", Default: `20`, Group: "gateway", Label: "立即试调每小时次数上限"},
	{Key: "max_body_mb", Default: `4`, Group: "gateway", Label: "请求体上限（MB）"},
	{Key: "max_chunk_kb", Default: `1024`, Group: "gateway", Label: "流式单分片上限（KB）"},
	{Key: "max_response_mb", Default: `32`, Group: "gateway", Label: "非流式响应上限（MB）"},
	{Key: "max_stream_mb", Default: `64`, Group: "gateway", Label: "流式响应总量上限（MB）"},
	{Key: "playground_hourly_limit", Default: `200`, Group: "gateway", Label: "在线体验每小时调用次数上限"},
	{Key: "replay_max_bytes", Default: `1048576`, Group: "gateway", Label: "可重试请求体上限"},
	{Key: "stream_timeout_seconds", Default: `60`, Group: "gateway", Label: "首字超时（秒）"},

	// 平台采购
	{Key: "po_availability_min_sample_ppm", Default: `800000`, Group: "procurement", Label: "可用率样本门槛", Auto: true, Code: "Z33"},
	{Key: "po_confirm_timeout_days", Default: `7`, Group: "procurement", Label: "供应商确认期限（天）"},
	{Key: "po_deduction_appeal_days", Default: `7`, Group: "procurement", Label: "扣款申辩期（天）"},
	{Key: "po_deduction_super_threshold", Default: `50000000000`, Group: "procurement", Label: "扣款超管审批门槛"},
	{Key: "po_deposit_full_threshold", Default: `50000000000`, Group: "procurement", Label: "要求保证金的预付门槛"},
	{Key: "po_deposit_ratio_ppm", Default: `200000`, Group: "procurement", Label: "履约保证金比例"},
	{Key: "po_deposit_relay", Default: `true`, Group: "procurement", Label: "中转挂牌要求保证金"},
	{Key: "po_golive_timeout_days", Default: `7`, Group: "procurement", Label: "上线验真期限（天）"},
	{Key: "po_grade_cap_factor_ppm", Default: `{"watch": 500000, "normal": 1000000, "preferred": 2000000, "suspended": 0}`, Group: "procurement", Label: "预付上限等级系数"},
	{Key: "po_overdue_remind_days", Default: `3`, Group: "procurement", Label: "到期前提醒天数", Range: rng(0, 30)},
	{Key: "po_overshoot_ppm", Default: `10000`, Group: "procurement", Label: "预付穿透比例"},
	{Key: "po_payment_review_threshold", Default: `50000000000`, Group: "procurement", Label: "采购付款第二人复核门槛"},
	{Key: "po_platform_seller", Default: `""`, Group: "procurement", Label: "平台采购挂牌主体"},
	{Key: "po_prepay_cap", Default: `200000000000`, Group: "procurement", Label: "单供应商预付上限"},
	{Key: "po_prepay_days", Default: `30`, Group: "procurement", Label: "预付上限按日均成交天数"},
	{Key: "po_prepay_new_cap", Default: `10000000000`, Group: "procurement", Label: "新供应商首单预付上限"},
	{Key: "po_quality_defaults", Default: `{"response": {"fix_ppm": 50000, "plan_ppm": 20000, "fix_hours": 72, "plan_hours": 24, "respond_ppm": 10000, "window_days": 30, "respond_hours": 4}, "availability": {"cap_ppm": 300000, "step_ppm": 10000, "target_ppm": 990000, "deduct_ppm_per_step": 50000}, "substitution": {"clawback": true, "penalty_ppm": 0}}`, Group: "procurement", Label: "默认质量扣款规则"},
	{Key: "po_recovery_pay_days", Default: `15`, Group: "procurement", Label: "追偿付款期限", Range: rng(1, 90)},
	{Key: "po_refund_pay_days", Default: `15`, Group: "procurement", Label: "退还预付到账期限", Range: rng(1, 90)},
	{Key: "po_renewal_lead_days", Default: `30`, Group: "procurement", Label: "续采提前起草天数", Auto: true, Code: "Z30"},
	{Key: "po_review_threshold", Default: `50000000000`, Group: "procurement", Label: "采购单超管审批门槛"},
	{Key: "po_statement_confirm_days", Default: `7`, Group: "procurement", Label: "采购对账单确认期（天）"},
	{Key: "po_statement_day", Default: `3`, Group: "procurement", Label: "采购对账单生成日", Range: rng(1, 28)},

	// 卖家等级与可信报告
	{Key: "seller_grade_rules", Default: `{}`, Group: "trust", Label: "卖家等级规则"},
	{Key: "seller_grade_watch_weight_ppm", Default: `500000`, Group: "trust", Label: "观察级路由权重系数"},
	{Key: "trust_appeal_reply_days", Default: `5`, Group: "trust", Label: "申诉答复期限（天）"},
	{Key: "trust_report_params", Default: `{}`, Group: "trust", Label: "可信报告判定参数"},

	// 会计与开票
	{Key: "acct_output_vat_rate_ppm", Default: `60000`, Group: "accounting", Label: "销项税计提税率"},
	{Key: "buyer_invoice_enabled", Default: `false`, Group: "accounting", Label: "买家在线申请开票", Review: true},
	{Key: "buyer_invoice_item_name", Default: `"*信息技术服务*模型调用服务费"`, Group: "accounting", Label: "买家发票商品和服务名称", Auto: true, Code: "Z37"},
	{Key: "buyer_invoice_notice", Default: `"每月 1 日生成上月账单。确认开票申请后，财务一般在 5 个工作日内开具，开好后可在本页下载；开票信息有误或需要专用发票，请先到「账号设置 › 开票信息」修改后再申请。"`, Group: "accounting", Label: "买家开票说明"},
	{Key: "invoice_buyer_name", Default: `""`, Group: "accounting", Label: "平台购买方名称（采购发票）"},
	{Key: "invoice_buyer_tax_id", Default: `""`, Group: "accounting", Label: "平台购买方税号（采购发票）"},

	// 自动处理通用
	{Key: "auto_repeat_max", Default: `3`, Group: "automation", Label: "反复出现次数上限", Range: rng(0, 100), Auto: true},
	{Key: "auto_repeat_window_days", Default: `7`, Group: "automation", Label: "反复出现统计窗口（天）", Range: rng(1, 90), Auto: true},

	// 通知
	{Key: "staff_notify_webhook", Default: `{"url": "", "kind": ""}`, Group: "notify", Label: "员工通知机器人", Review: true},

	// 运营主体与协议
	{Key: "agreement_clauses", Default: `{"sensitive_pi": "【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。", "tax_reporting": "【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。", "ai_content_label": "【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。"}`, Group: "legal", Label: "协议补充条款", Review: true},
	{Key: "operator_entity", Default: `{"name": "示例网络科技有限公司", "uscc": "", "email": "", "phone": "", "address": ""}`, Group: "legal", Label: "运营主体", Review: true},

	// 内容安全
	{Key: "content_hit_meta_days", Default: `365`, Group: "content_safety", Label: "命中处置记录留存天数", Range: rng(190, 3650)},
	{Key: "content_safety_body_max_kb", Default: `64`, Group: "content_safety", Label: "命中正文留存上限（KB）", Range: rng(4, 1024)},
	{Key: "content_safety_embed_check", Default: `false`, Group: "content_safety", Label: "向量与重排检查输入"},
	{Key: "content_safety_enabled", Default: `true`, Group: "content_safety", Label: "内容安全检查总开关", Review: true},
	{Key: "content_safety_fail_mode", Default: `"closed_input_open_output"`, Group: "content_safety", Label: "审核服务异常时的处理策略", Review: true, Enum: []string{settings.FailClosedInputOpenOutput, settings.FailClosed, settings.FailOpen}},
	{Key: "content_safety_final_timeout_ms", Default: `1500`, Group: "content_safety", Label: "流式结束前检查超时（毫秒）", Range: rng(200, 10_000)},
	{Key: "content_safety_guard_mode", Default: `"off"`, Group: "content_safety", Label: "阿里云 AI 安全护栏模式", Enum: []string{settings.GuardOff, settings.GuardSample, settings.GuardAlways}},
	{Key: "content_safety_guard_price_per_10k", Default: `15`, Group: "content_safety", Label: "护栏单价（元 / 万次）", Range: rng(0, 100_000)},
	{Key: "content_safety_guard_sample_percent", Default: `10`, Group: "content_safety", Label: "护栏抽检比例（%）", Range: rng(0, 100)},
	{Key: "content_safety_guard_watch_days", Default: `7`, Group: "content_safety", Label: "重点用户全量送检天数", Range: rng(0, 90)},
	{Key: "content_safety_image_policy", Default: `"allow_unchecked"`, Group: "content_safety", Label: "图片与文件处理策略", Enum: []string{settings.ImageAllowUnchecked, settings.ImageReject}},
	{Key: "content_safety_input_max_chars", Default: `60000`, Group: "content_safety", Label: "单次请求送检字数上限", Range: rng(2000, 1_000_000)},
	{Key: "content_safety_input_timeout_ms", Default: `2000`, Group: "content_safety", Label: "输入检查超时（毫秒）", Range: rng(200, 10_000)},
	{Key: "content_safety_output_enabled", Default: `true`, Group: "content_safety", Label: "输出检查开关", Review: true},
	{Key: "content_safety_qps_limit", Default: `40`, Group: "content_safety", Label: "每秒送检次数上限", Range: rng(1, 10_000)},
	{Key: "content_safety_repeat_max", Default: `3`, Group: "content_safety", Label: "重复命中升级次数", Range: rng(1, 100)},
	{Key: "content_safety_repeat_window_hours", Default: `24`, Group: "content_safety", Label: "重复命中统计窗口（小时）", Range: rng(1, 720)},
	{Key: "content_safety_stream_first_chars", Default: `150`, Group: "content_safety", Label: "流式输出首段送检字数", Range: rng(20, 2000)},
	{Key: "content_safety_stream_overlap_chars", Default: `50`, Group: "content_safety", Label: "流式输出分段重叠字数", Range: rng(0, 500)},
	{Key: "content_safety_stream_segment_chars", Default: `500`, Group: "content_safety", Label: "流式输出每段送检字数", Range: rng(50, 2000)},
	{Key: "content_safety_view_ttl_minutes", Default: `30`, Group: "content_safety", Label: "查看正文审批有效期（分钟）", Range: rng(5, 1440)},

	// 审批与模块
	{Key: "admin_modules", Default: `{"cases": false, "accounting": false, "bank_files": false, "procurement": false, "account_links": false}`, Group: "approval", Label: "功能模块"},
	{Key: "approval_single_admin", Default: `true`, Group: "approval", Label: "单管理员模式"},

	// 短信
	{Key: "channel_sms", Default: `{"enabled": false, "endpoint": "", "sign_name": "", "access_key_id": "", "credential_id": "", "template_code": "", "template_code_bind": "", "template_code_login": "", "template_code_reset": "", "template_code_register": ""}`, Group: "sms", Label: "短信（阿里云）"},

	// 在线支付
	{Key: "channel_alipay", Default: `{"app_id": "", "enabled": false, "gateway": "", "seller_id": "", "return_url": "", "notify_base": ""}`, Group: "pay_online", Label: "支付宝"},
	{Key: "channel_alipay_certify", Default: `{"enabled": false, "return_url": ""}`, Group: "pay_online", Label: "支付宝身份验证（个人实名）"},
	{Key: "channel_wechat_pay", Default: `{"app_id": "", "mch_id": "", "enabled": false, "cert_serial": "", "notify_base": "", "public_key_id": ""}`, Group: "pay_online", Label: "微信支付"},

	// 告警通知
	{Key: "channel_robots", Default: `{"enabled": false, "alert_kind": "", "finance_kind": ""}`, Group: "alert", Label: "告警与员工通知机器人"},

	// 站点信息
	{Key: "site_info", Default: `{"icp_no": "", "psb_no": "", "vats_no": "", "rules_url": "", "license_url": "", "complaint_contact": ""}`, Group: "site", Label: "站点信息（页脚公示）"},

	// 内容安全护栏
	{Key: "channel_moderation", Default: `{"region": "", "enabled": false, "endpoint": "", "access_key_id": "", "credential_id": "", "service_input": "", "service_output": ""}`, Group: "guard", Label: "阿里云 AI 安全护栏接入"},

	// 邮件
	{Key: "channel_email", Default: `{"mode": "", "enabled": false, "endpoint": "", "smtp_host": "", "from_alias": "", "account_name": "", "access_key_id": "", "credential_id": ""}`, Group: "email", Label: "邮件推送（阿里云）"},
}

// 以下由登记表生成，按键查找用（包级变量按依赖顺序初始化，早于任何 init）。
var (
	settingSpecs = func() map[string]*settingSpec {
		m := make(map[string]*settingSpec, len(settingRegistry))
		for i := range settingRegistry {
			m[settingRegistry[i].Key] = &settingRegistry[i]
		}
		return m
	}()
	// settingLabels 是中文名（短名；完整说明仍看 description）。
	settingLabels = func() map[string]string {
		m := make(map[string]string, len(settingRegistry))
		for _, s := range settingRegistry {
			m[s.Key] = s.Label
		}
		return m
	}()
	// intRules 是整数型设置的取值范围；未登记范围的整数键默认 [0, +∞)，*_ppm 默认 [0, 1,000,000]。
	intRules = func() map[string]intRule {
		m := map[string]intRule{}
		for _, s := range settingRegistry {
			if s.Range != nil {
				m[s.Key] = *s.Range
			}
		}
		return m
	}()
	// enumRules 是只能取固定几个值的字符串型设置。
	enumRules = func() map[string][]string {
		m := map[string][]string{}
		for _, s := range settingRegistry {
			if len(s.Enum) > 0 {
				m[s.Key] = s.Enum
			}
		}
		return m
	}()
)
