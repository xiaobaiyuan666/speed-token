-- 日分区表向前多建 3 天：迟到的用量（长请求、补录、对账回看）以及跨 UTC 日的测试数据都需要前几天的分区。
-- 多出的空分区没有代价；过期分区仍由各负责模块删除。
CREATE OR REPLACE FUNCTION st_ensure_partitions_all() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  PERFORM st_ensure_partitions('usage_records', 'month', 1, 3);
  PERFORM st_ensure_partitions('request_meters', 'day', 3, 14);
  PERFORM st_ensure_partitions('listing_stats_5m', 'day', 3, 14);
END $$;

SELECT st_ensure_partitions_all();
