-- 内置自动化（00 D84，《方案-内置自动化》第 2、4 节第 1 批）：自动化是流程本身，不是开关。
--
-- （1）在线申请开票改由普通业务开关 buyer_invoice_enabled 控制，照搬原 auto_buyer_bills 的当前值与默认值
--      （每月生成买家账单改为内置规则、无条件执行；开具仍由财务办理）。必须在删除 auto_buyer_bills 之前执行。
-- （2）删除全部自动处理开关（auto_* 布尔项、listing_auto_approve）与每周 5% 抽查比例 auto_sample_ratio_ppm。
--      代码里规则已没有开关（automation.Rule 去掉 Switch，Enabled 恒为 true），先改代码再删行，规则不会被悄悄关掉。
--      这些键的系统设置复核单（含待复核的中间状态）一并删除：setting_change_requests.key 外键指向 system_settings，
--      原复核与修改记录仍在审计日志（settings.change_request / change_approve / update）。
-- （3）每周抽查下线：auto_actions 的 sampled_at / checked_* 与 auto_sample_runs 只留历史，不再写入；
--      已抽中未出结论的不再进待办（「自动处理抽查」待办已删除），这里不改数据。
-- 金额上限、天数等阈值仍是系统设置参数，不动。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description, default_value)
SELECT 'buyer_invoice_enabled', COALESCE(s.value, 'false'::jsonb),
       'D84 买家在线申请开票是否开放（开具仍由财务办理）；关闭时月度账单照常生成，买家通过站内信联系平台开票。默认关闭，待老板确认（买家开票口径待税务师）后打开',
       COALESCE(s.default_value, 'false'::jsonb)
  FROM (SELECT 1) one LEFT JOIN system_settings s ON s.key = 'auto_buyer_bills'
ON CONFLICT (key) DO NOTHING;

DELETE FROM setting_change_requests WHERE key IN ('auto_acct_month_package', 'auto_kyc_individual', 'auto_kyc_enterprise', 'auto_settle_invoice_check', 'auto_statement_deemed_confirm', 'auto_payout_verify', 'auto_settle_after_lock', 'auto_settle_approve', 'auto_statement_lock', 'auto_refund_keep_keys', 'auto_content_safety_disable_key', 'auto_refund_approve', 'auto_refund_retry', 'auto_recharge_abnormal_credit', 'auto_recharge_abnormal_return', 'auto_recharge_duplicate_return', 'auto_balance_alert_default', 'auto_recharge_supersede', 'auto_bank_statement_match', 'auto_offline_order_expire', 'auto_dispute_refund', 'auto_dispute_reject', 'auto_dispute_forward', 'auto_dispute_seller_agree', 'auto_listing_retest', 'auto_po_renewal_draft', 'auto_po_sale_price', 'auto_po_invoice_check', 'auto_po_payment_create', 'auto_po_draft', 'auto_po_availability_draft', 'auto_supplier_contact_change', 'listing_auto_approve', 'auto_po_deduction_effective', 'auto_trust_appeal_accept', 'auto_suspect_watch', 'auto_concentration_clear', 'auto_risk_close', 'auto_listing_price_rule', 'auto_buyer_bills', 'auto_reconcile_diff_close', 'auto_upstream_cost_sync', 'auto_sample_ratio_ppm');

DELETE FROM system_settings WHERE key IN ('auto_acct_month_package', 'auto_kyc_individual', 'auto_kyc_enterprise', 'auto_settle_invoice_check', 'auto_statement_deemed_confirm', 'auto_payout_verify', 'auto_settle_after_lock', 'auto_settle_approve', 'auto_statement_lock', 'auto_refund_keep_keys', 'auto_content_safety_disable_key', 'auto_refund_approve', 'auto_refund_retry', 'auto_recharge_abnormal_credit', 'auto_recharge_abnormal_return', 'auto_recharge_duplicate_return', 'auto_balance_alert_default', 'auto_recharge_supersede', 'auto_bank_statement_match', 'auto_offline_order_expire', 'auto_dispute_refund', 'auto_dispute_reject', 'auto_dispute_forward', 'auto_dispute_seller_agree', 'auto_listing_retest', 'auto_po_renewal_draft', 'auto_po_sale_price', 'auto_po_invoice_check', 'auto_po_payment_create', 'auto_po_draft', 'auto_po_availability_draft', 'auto_supplier_contact_change', 'listing_auto_approve', 'auto_po_deduction_effective', 'auto_trust_appeal_accept', 'auto_suspect_watch', 'auto_concentration_clear', 'auto_risk_close', 'auto_listing_price_rule', 'auto_buyer_bills', 'auto_reconcile_diff_close', 'auto_upstream_cost_sync', 'auto_sample_ratio_ppm');
