// Package retention 是数据清理的法定下限。
//
// 任何清理任务删数据前都要保证不早于这里的下限；常量只能调大，不能调小（调小前须有律师书面意见）。
//
//   - 元数据日志（IP、UA、请求 ID 这类安全与排障日志）：不少于 6 个月，下限取 190 天
//     （网络安全法（2026-01-01 修正施行）第 23 条：网络日志留存不少于六个月）。
//   - 交易记录：计费明细、资金流水、对账单、争议、路由记录（调用 ID 对应哪个挂牌）、卖家身份信息：
//     自交易完成、结案或卖家退出平台之日起不少于 3 年（电子商务法第 31 条；网络交易监督管理办法第 31 条；
//     网络数据安全管理条例第 12 条：委托处理记录至少 3 年）。
//   - 卖家身份材料保存到退出平台后满 3 年，不适用普通实名材料删除后的 30 天清理周期。
//
// 现状（2026-11-18 核对）：usage_records、钱包流水、对账单、争议、实名记录与材料都没有清理任务（不删）；
// 有清理任务的是 gateway_rejections（拒绝日志，含 IP、请求 ID，按 MetadataLogMinDays）、request_meters（计量比对，
// 请求 ID 已在 usage_records 永久保留，≥ 67 天）、usage_events_raw（回调原始行，7 天，权威数据在 usage_records）、
// listing_stats_5m（聚合统计，35 天）、代发文件（明文账号，按小时清；付款记录本身不删）、
// content_hits（内容安全命中，正文密文满 ContentHitBodyMonths 个月清除，处置元数据按 content_hit_meta_days、
// 不低于 MetadataLogMinDays；法律保全期间两者都不清）。
package retention

import "time"

const (
	// MetadataLogMinDays 是元数据日志（IP、UA、请求 ID）的清理下限（天）。
	MetadataLogMinDays = 190
	// TradeRecordMinDays 是交易记录与卖家身份信息的清理下限（天，3 年按 3 × 365 + 1 取整）。
	TradeRecordMinDays = 3*365 + 1
	// ContentHitBodyMonths 是内容安全命中正文（密文）的留存月数：满这么多个月清除正文，
	// 只留处置元数据。这是留存期而不是下限：既不能早清（网络安全法六个月日志），也不能晚清（方案 B 只许这一个例外）。
	ContentHitBodyMonths = 6
	// ContentHitMetaDefaultDays 是命中处置元数据的默认留存天数（设置项 content_hit_meta_days 的默认值）；
	// 实际清理用 MetadataLogCutoff，不低于 MetadataLogMinDays。
	ContentHitMetaDefaultDays = 365
)

// ContentHitBodyPurgeAt 返回命中正文应清除的时间（content_hits.body_purge_at = 命中时间 + 6 个月，按日历月）。
func ContentHitBodyPurgeAt(createdAt time.Time) time.Time {
	return createdAt.AddDate(0, ContentHitBodyMonths, 0)
}

// MetadataLogCutoff 返回元数据日志可以删除的时间上界：早于它的才能删。days 小于下限时按下限。
func MetadataLogCutoff(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(max(days, MetadataLogMinDays)) * 24 * time.Hour)
}

// TradeRecordCutoff 返回交易记录（自交易完成、结案或退出平台起算）可以删除的时间上界。days 小于下限时按下限。
func TradeRecordCutoff(endedAt time.Time, days int) time.Time {
	return endedAt.Add(time.Duration(max(days, TradeRecordMinDays)) * 24 * time.Hour)
}
