-- 挂牌路由份额日汇总（00 A391，《方案-对标补齐》第 2 波「卖家经营分析」）。
-- 由协调人先建，供两组共用：网关记录（R1 组：每次选路时候选集里的每个挂牌 candidate_n +1，最终转发的挂牌 selected_n +1，
-- 先记 Redis、worker 定时落表），卖家经营分析读取（S 组：路由份额 = selected_n ÷ candidate_n）。
-- day 为北京时间自然日。只记买家请求，探针、试调不记。

CREATE TABLE IF NOT EXISTS listing_route_daily (
  listing_id   BIGINT NOT NULL,
  day          DATE   NOT NULL,
  candidate_n  BIGINT NOT NULL DEFAULT 0,
  selected_n   BIGINT NOT NULL DEFAULT 0,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (listing_id, day)
);
CREATE INDEX IF NOT EXISTS listing_route_daily_day ON listing_route_daily (day);
