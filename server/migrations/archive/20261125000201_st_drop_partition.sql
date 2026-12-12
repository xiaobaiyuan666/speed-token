-- 删过期日分区的受控入口（00 A394（上线前安全检查））。
--
-- 生产里 api / worker / probe 以 st_app 连库，st_app 不是任何表的属主；DROP TABLE 要求是属主，
-- gateway.meter_cleanup（request_meters）与 market.stats_cleanup（listing_stats_5m）直接 DROP 会报 must be owner。
-- 改为两处都调 st_drop_partition(parent, part)：以属主身份执行（SECURITY DEFINER，固定 search_path），
-- 只认这两张父表、只认 st_ensure_partitions 起的 <父表>_YYYYMMDD 分区名，且分区整天早于各自的最短保留期
-- （与 Go 常量一致：gateway.MinMeterRetentionDays = 67、market.StatsRetention = 35 天），误调也删不到保留期内的数据；
-- usage_records 不允许删。原来只在 deploy/prod/postgres/biz-grants.sql 里建，开发与测试库没有，现挪进迁移；
-- 给 st_app 的 GRANT EXECUTE 仍在 biz-grants.sql（st_app 只在生产存在）。
--
-- 保留期判定：分区当天 + 1 天（上界）<= 库里的 UTC 今天 - 最短保留天数，与 Go 侧「上界不晚于 now - N 天」等价。
-- 应用与库的时钟在零点附近有偏差时可能差一天：保留期内单独用 SQLSTATE 55000（object_not_in_prerequisite_state）报错，
-- Go 侧遇到它跳过该分区、下次再删；父表或分区名不对用 42501 / 22023，Go 侧照常报错。
--
-- search_path 固定为执行迁移时的 schema（生产是 public；测试是每个测试自己的 schema），分区查找与 DROP 都限定在该 schema。

SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION st_drop_partition(parent text, part text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
  min_days int := CASE parent WHEN 'request_meters' THEN 67 WHEN 'listing_stats_5m' THEN 35 END;
  sch text := current_schema();
  day date;
BEGIN
  IF min_days IS NULL THEN
    RAISE EXCEPTION 'st_drop_partition: 不允许删除 % 的分区', parent USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF part IS NULL OR part !~ ('^' || parent || '_[0-9]{8}$') THEN
    RAISE EXCEPTION 'st_drop_partition: % 不是 %_YYYYMMDD 形式的日分区', part, parent USING ERRCODE = 'invalid_parameter_value';
  END IF;
  BEGIN
    day := to_date(right(part, 8), 'YYYYMMDD');
  EXCEPTION WHEN OTHERS THEN
    RAISE EXCEPTION 'st_drop_partition: % 的日期无效', part USING ERRCODE = 'invalid_parameter_value';
  END;
  IF to_char(day, 'YYYYMMDD') <> right(part, 8) THEN
    RAISE EXCEPTION 'st_drop_partition: % 的日期无效', part USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF day + 1 > (now() AT TIME ZONE 'UTC')::date - min_days THEN
    RAISE EXCEPTION 'st_drop_partition: % 还在最短保留期（% 天）内', part, min_days USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_inherits i
                   JOIN pg_class c ON c.oid = i.inhrelid
                   JOIN pg_class p ON p.oid = i.inhparent
                   JOIN pg_namespace n ON n.oid = c.relnamespace
                   JOIN pg_namespace pn ON pn.oid = p.relnamespace
                  WHERE p.relname = parent AND c.relname = part AND n.nspname = sch AND pn.nspname = sch) THEN
    RETURN false;
  END IF;
  EXECUTE format('DROP TABLE %I.%I', sch, part);
  RETURN true;
END $$;

-- 固定 search_path 为当前 schema（+ pg_temp 放最后，防临时 schema 里同名对象抢先解析）
DO $$ BEGIN
  EXECUTE format('ALTER FUNCTION st_drop_partition(text, text) SET search_path = %I, pg_temp', current_schema());
END $$;
REVOKE EXECUTE ON FUNCTION st_drop_partition(text, text) FROM PUBLIC;
