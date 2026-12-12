-- 系统设置默认值与平台科目（生产、开发都需要；开发用的模型目录、官方端点、超管账号在 seed 子命令里）。
-- 单位：金额一律微元（1 元 = 1,000,000），比例一律 ppm（1% = 10,000），时长在键名里写单位。
-- 参数名以《00-统一口径》《业务规则》《技术架构》为准；文档只写了中文没给参数名的，键名由底座定，description 里注明。

INSERT INTO system_settings (key, value, description) VALUES
  -- 审核与准入
  ('listing_auto_approve',           'false',          'A22 验真通过后免人工审核的全局开关；默认关闭，待老板确认'),
  ('auto_approve_min_days',          '14',             '4.3 免审条件之一：卖出能力开通满多少天'),
  ('individual_settlement_enabled',  'false',          'A10 个人卖家能否发起结算申请；默认关闭，待老板确认（税务处理需税务师确认）'),
  ('kyc_required_amount',            '1000000000',     'A35 未实名用户累计充值上限（1,000 元）；工作假设，待老板确认'),
  ('buy_requires_kyc',               'false',          'A35 打开后创建 Key 和充值前都要求实名'),
  ('accounts_per_identity',          '1',              '同一证件可实名的账号数'),
  ('reg_per_ip',                     '5',              '同一 IP 每日注册上限'),
  -- 余额与充值
  ('min_balance',                    '10000',          '可用余额低于它返回 402 insufficient_balance（0.01 元）'),
  ('recharge_min',                   '10000000',       '充值单笔下限（10 元）'),
  ('recharge_max_online',            '5000000000',     '在线充值单笔上限（5,000 元，示意）'),
  ('first_recharge_max',             '500000000',      '新用户首充上限（500 元，示意）'),
  ('refund_window_days',             '360',            '充值可退款期限（天，示意）'),
  ('refund_count_max',               '3',              '单笔订单最多退款次数'),
  ('refund_fast_hours',              '24',             '退款快速通道时限（小时）'),
  ('overspend_alert',                '5000000',        '单用户超支告警阈值（5 元）'),
  -- 观察期、对账单、结算
  ('hold_days_default',              '8',              '观察期默认天数 = 争议期 7 天 + 1 天（10.2）；键名由底座定'),
  ('hold_days_max',                  '15',             '观察期上限；默认值，待老板确认。调大前须先调大 SpendLogs、usage_ingest_keys、request_meters 的保留期'),
  ('statement_day',                  '10',             '每月几号生成上一自然月的对账单'),
  ('settle_min',                     '100000000',      '结算申请最低金额（100 元）'),
  ('settle_review_threshold',        '50000000000',    '结算申请超过该金额需超管复核（50,000 元）；默认值，待老板确认'),
  ('payout_account_cooldown_days',   '3',              '收款账户修改后的冷却期（天），期内不能发起结算申请'),
  ('income_transfer_min',            '1000000',        'A07 随时转单笔下限（1 元）'),
  ('income_transfer_daily_max',      '5000000000',     'A07 随时转单日上限（5,000 元，示例）；待老板确认'),
  ('debt_writeoff_days',             '90',             '欠款核销天数'),
  ('deposit_refund_days',            '30',             '保证金退还等待天数'),
  ('rebate_gmv_cap',                 '200000000000',   '10.5 服务费返还限前多少成交额（200,000 元）；默认值，待老板确认'),
  ('rebate_days',                    '90',             '10.5 服务费返还限卖出能力开通后多少天；默认值，待老板确认'),
  -- 风控
  ('concentration_min_amount',       '1000000000',     '12.3 A4 集中度检查的金额门槛（1,000 元）；默认值，待老板确认'),
  ('buyer_concentration_max_ppm',    '500000',         '单一买家占卖家成交额上限（50%）'),
  ('top3_concentration_max_ppm',     '800000',         '前三买家占卖家成交额上限（80%）'),
  ('spike_ratio',                    '10',             'Key 用量突增倍数'),
  ('spike_min',                      '20000000',       'Key 用量突增的最低金额（20 元）'),
  ('ip_count_max',                   '20',             '单 Key 每日调用 IP 数上限'),
  ('key_retention_days',             '7',             'Key 删除后的元数据保留天数'),
  ('dispute_reject_alert_ppm',       '800000',         '买家争议驳回率告警阈值'),
  ('dns_change_alert',               '5',              '资产解析地址变更次数告警阈值'),
  -- 定价与上架
  ('cap_grace_days',                 '7',              '挂牌价高于新限价上限的宽限天数，超期暂停（price_cap）；默认值，待老板确认'),
  ('price_raise_notice_hours',       '24',             '涨价生效等待（小时）'),
  ('price_change_daily_max',         '3',              '每个 listing 每 24 小时改价次数上限'),
  ('fx_update_threshold_ppm',        '20000',          '参考价汇率波动超过该比例时更新（2%）'),
  ('composite_price_weights',        '{"in": 3, "out": 1}', 'A34 综合单价 = (3 × 输入价 + 输出价) ÷ 4（比例为示意）'),
  ('default_listing_rpm',            '60',             'A31 卖家未填时的 RPM'),
  ('default_listing_tpm',            '200000',         'A31 卖家未填时的 TPM'),
  ('allowed_ports',                  '[443]',          '7.2 卖家接口地址允许的端口'),
  ('low_price_watch_days',           '14',             '低于限价下限的挂牌进入低价观察期的天数'),
  ('new_listing_days',               '14',             '新挂牌扶持期（天）'),
  ('new_listing_share_cap_ppm',      '100000',         '新挂牌流量份额上限（10%）'),
  ('suspicious_discount_ppm',        '500000',         '低于同模型最低价该比例视为可疑（50%）'),
  ('pause_max_days',                 '30',             '暂停超过该天数自动下架'),
  -- 验真与计量
  ('verify_daily_max',               '3',              'A23 卖家申请重新验真每 listing 每 24 小时次数'),
  ('self_test_daily_max',            '20',             '卖家自测每 listing 每日次数'),
  ('probe_daily_budget',             '20000000',       'A23 每 listing 每日探针预算（20 元）；默认值，待老板确认'),
  ('verify_token_budget',            '200000',         'A23 单次验真 token 上限；默认值，待老板确认'),
  ('fingerprint_daily',              '2',              '每 listing 每日指纹抽检次数'),
  ('usage_tolerance_in_ppm',         '50000',          '5.5 上游输入 token 高报容差（5%，示意）'),
  ('usage_tolerance_out_ppm',        '100000',         '5.5 上游输出 token 高报容差（10%，示意）'),
  ('usage_tolerance_ratio_extra_ppm','50000',          '5.5 ratio 法模型容差另加的比例（5 个百分点，示意）'),
  ('usage_abs_floor',                '50',             '5.5 短请求不触发偏差判定的 token 下限'),
  ('metering_mismatch_warn_ppm',     '20000',          '5.3 近 1 小时超容差占比降权阈值（2%）'),
  ('metering_mismatch_pause_ppm',    '100000',         '5.3 近 24 小时超容差占比暂停阈值（10%）'),
  ('estimated_usage_max_ppm',        '50000',          '估算计费占比上限（5%）'),
  ('recon_tolerance_ppm',            '100',            '对账金额容差（万分之一）'),
  ('ttft_max_ms',                    '10000',          '首字延迟上限（毫秒）'),
  -- 交易大厅
  ('market_min_samples',             '50',             '24 小时样本数低于它的质量列显示「—」'),
  -- 争议
  ('dispute_window_days',            '7',              '成交后可发起争议的天数'),
  ('dispute_reply_hours',            '48',             '卖家回应时限（小时）'),
  ('dispute_decide_days',            '5',              '运营裁决时限（工作日）'),
  -- 网关（与环境变量 ST_GATEWAY_* 同名项以环境变量为准，这里供管理端展示）
  ('max_body_mb',                    '4',              '请求体上限（MB）'),
  ('max_response_mb',                '32',             '非流式响应体上限（MB）'),
  ('max_stream_mb',                  '64',             '流式响应总量上限（MB）'),
  ('max_chunk_kb',                   '1024',           '流式单个分片上限（KB）'),
  ('stream_timeout_seconds',         '60',             '首字超时（秒）'),
  ('connect_timeout_seconds',        '10',             '上游建连超时（秒）'),
  ('replay_max_bytes',               '1048576',        '首字节前失败可重试的请求体上限（1MB）')
ON CONFLICT (key) DO NOTHING;

INSERT INTO platform_accounts (code, name) VALUES
  ('fee_income',     '服务费收入'),
  ('marketing_gift', '营销费用（赠金消耗）'),
  ('verify_cost',    '验真成本'),
  ('bad_debt',       '坏账'),
  ('prepaid',        '预收款'),
  ('self_operated',  '自营收入')
ON CONFLICT (code) DO NOTHING;
