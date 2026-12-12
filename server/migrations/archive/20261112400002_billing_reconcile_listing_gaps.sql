-- billing：按 listing 的「网关成功记录 − SpendLogs 行」缺行监控（00 A36(4)；02 5.3、9.4；03 4.3）。
-- 日对账（有 SpendLogs 连接时）每个北京自然日每个挂牌一行，重跑覆盖。连续 reconcile_gap_pause_days 日 missing_n ≥ reconcile_gap_min
-- 的挂牌由 billing 调 asset.AutoPause 暂停，pause_reason = reconcile（上游响应 ID 重复导致 SpendLogs 丢行，第 0 期 V12）。
CREATE TABLE reconcile_listing_gaps (
  listing_id  BIGINT NOT NULL,
  day         DATE NOT NULL,                     -- 北京时间自然日
  run_id      BIGINT REFERENCES reconcile_runs(id),
  gateway_n   BIGINT NOT NULL DEFAULT 0,         -- 当日网关成功记录条数（request_meters，不含补录）
  spendlogs_n BIGINT NOT NULL DEFAULT 0,         -- 其中在 SpendLogs 找到同一 call id 的条数
  missing_n   BIGINT NOT NULL DEFAULT 0,         -- gateway_n − spendlogs_n
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (listing_id, day)
);
CREATE INDEX reconcile_listing_gaps_day_idx ON reconcile_listing_gaps (day) WHERE missing_n > 0;

INSERT INTO system_settings (key, value, description) VALUES
  ('reconcile_gap_pause_days', '2', '5.3 网关成功记录多于 SpendLogs 连续该天数自动暂停，pause_reason=reconcile'),
  ('reconcile_gap_min',        '1', '5.3 当日缺行条数达到该值才计为「为正」')
ON CONFLICT (key) DO NOTHING;
