-- 迁移基线（评审 R14）：等价于在全新的库上依次执行 server/migrations/archive/ 全部文件，覆盖的版本见 manifest.json。
-- 由 server/scripts/gen-baseline.sh 生成（pg_dump 后处理），不要手改；只在全新的库上由 migrate 在一个事务里执行。
-- 对象建在执行时的当前 schema（search_path 第一个）里。

-- 0001_init：价格版本、费率规则生效区间不重叠的排他约束需要
CREATE EXTENSION IF NOT EXISTS btree_gist;

--
-- PostgreSQL database dump
--


-- Dumped from database version 16.15
-- Dumped by pg_dump version 16.15

SET LOCAL statement_timeout = 0;
SET LOCAL lock_timeout = 0;
SET LOCAL idle_in_transaction_session_timeout = 0;
SET LOCAL client_encoding = 'UTF8';
SET LOCAL standard_conforming_strings = on;
SET LOCAL check_function_bodies = false;
SET LOCAL xmloption = content;
SET LOCAL client_min_messages = warning;
SET LOCAL row_security = off;

--
-- Name: -; Type: SCHEMA; Schema: -; Owner: -
--



--
-- Name: st_agreement_render_params_fill(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_agreement_render_params_fill() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.render_params_sha256 IS NULL THEN
    NEW.render_params_sha256 := st_agreement_render_params_now();
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_agreement_render_params_frozen(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_agreement_render_params_frozen() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.render_params_sha256 IS NOT NULL AND NEW.render_params_sha256 IS DISTINCT FROM OLD.render_params_sha256 THEN
    RAISE EXCEPTION 'agreements.render_params_sha256 登记后不能修改（改运营主体或补充条款须登记新版本协议，00 D71）';
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_agreement_render_params_now(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_agreement_render_params_now() RETURNS text
    LANGUAGE plpgsql
    AS $$
DECLARE
  p JSONB;
  h TEXT;
BEGIN
  p := jsonb_build_object(
    'operator', COALESCE((SELECT value FROM system_settings WHERE key = 'operator_entity'), '{}'::jsonb),
    'clauses',  COALESCE((SELECT value FROM system_settings WHERE key = 'agreement_clauses'), '{}'::jsonb));
  h := encode(sha256(convert_to(p::text, 'UTF8')), 'hex');
  INSERT INTO agreement_render_params (sha256, params) VALUES (h, p) ON CONFLICT (sha256) DO NOTHING;
  RETURN h;
END $$;


--
-- Name: st_agreement_signature_hash(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_agreement_signature_hash() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.content_sha256 IS NULL THEN
    SELECT COALESCE(a.content_sha256, f.sha256) INTO NEW.content_sha256
      FROM agreements a LEFT JOIN files f ON f.key = a.content_key
     WHERE a.id = NEW.agreement_id;
  END IF;
  IF NEW.render_params_sha256 IS NULL THEN
    SELECT a.render_params_sha256 INTO NEW.render_params_sha256 FROM agreements a WHERE a.id = NEW.agreement_id;
    IF NEW.render_params_sha256 IS NULL THEN
      NEW.render_params_sha256 := st_agreement_render_params_now();
    END IF;
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_audit_logs_guard(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_audit_logs_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  seal_cols text[] := ARRAY['chain_seq', 'sealed_at', 'prev_hash', 'hash'];
BEGIN
  IF TG_OP = 'UPDATE'
     AND OLD.hash IS NULL AND OLD.chain_seq IS NULL AND OLD.prev_hash IS NULL AND OLD.sealed_at IS NULL
     AND NEW.hash IS NOT NULL AND NEW.chain_seq IS NOT NULL AND NEW.prev_hash IS NOT NULL AND NEW.sealed_at IS NOT NULL
     AND (to_jsonb(NEW) - seal_cols) = (to_jsonb(OLD) - seal_cols) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION '% 是只追加的审计表，禁止 %（只允许上链时写一次 chain_seq、sealed_at、prev_hash、hash）', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;


--
-- Name: st_audit_roots_guard(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_audit_roots_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  store_cols text[] := ARRAY['storage_key', 'storage_sha256', 'stored_at'];
BEGIN
  IF TG_OP = 'UPDATE' AND OLD.storage_key IS NULL AND NEW.storage_key IS NOT NULL
     AND (to_jsonb(NEW) - store_cols) = (to_jsonb(OLD) - store_cols) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION '% 只允许回填一次对象存储信息，禁止 %', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;


--
-- Name: st_check_model_aliases(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_check_model_aliases() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  dup text;
BEGIN
  SELECT a INTO dup FROM unnest(NEW.aliases) a GROUP BY a HAVING count(*) > 1 LIMIT 1;
  IF dup IS NOT NULL THEN
    RAISE EXCEPTION '别名 % 在同一模型里重复', dup USING ERRCODE = 'unique_violation';
  END IF;
  SELECT a INTO dup FROM unnest(NEW.aliases) a
   WHERE EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code <> NEW.model_code
                   AND (m.model_code = a OR a = ANY (m.aliases)))
      OR a = NEW.model_code
   LIMIT 1;
  IF dup IS NOT NULL THEN
    RAISE EXCEPTION '别名 % 与其他模型名或别名冲突', dup USING ERRCODE = 'unique_violation';
  END IF;
  IF EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code <> NEW.model_code AND NEW.model_code = ANY (m.aliases)) THEN
    RAISE EXCEPTION '模型名 % 已被用作别名', NEW.model_code USING ERRCODE = 'unique_violation';
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_check_reversal(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_check_reversal() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  orig_gross bigint;
  reversed bigint;
BEGIN
  IF NEW.type <> 3 THEN
    RETURN NEW;
  END IF;
  SELECT gross_amount INTO orig_gross FROM settlement_entries WHERE id = NEW.reverses_entry_id FOR UPDATE;
  SELECT COALESCE(-sum(gross_amount), 0) INTO reversed FROM settlement_entries
   WHERE reverses_entry_id = NEW.reverses_entry_id AND type = 3;
  IF reversed - NEW.gross_amount > orig_gross THEN
    RAISE EXCEPTION '冲正累计 % 超过原明细金额 %', reversed - NEW.gross_amount, orig_gross USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_drop_partition(text, text); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_drop_partition(parent text, part text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    AS $_$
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
END $_$;


--
-- Name: st_ensure_partitions(text, text, integer, integer); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_ensure_partitions(parent text, unit text, back integer, ahead integer) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
  base timestamptz := date_trunc(unit, now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
  step interval := ('1 ' || unit)::interval;
  s timestamptz;
  pname text;
BEGIN
  IF unit NOT IN ('day', 'month') THEN
    RAISE EXCEPTION 'unit must be day or month';
  END IF;
  FOR i IN -back..ahead LOOP
    s := base + step * i;
    pname := parent || '_' || to_char(s AT TIME ZONE 'UTC', CASE unit WHEN 'day' THEN 'YYYYMMDD' ELSE 'YYYYMM' END);
    EXECUTE format('CREATE TABLE IF NOT EXISTS %I PARTITION OF %I FOR VALUES FROM (%L) TO (%L)',
                   pname, parent, s, s + step);
  END LOOP;
END $$;


--
-- Name: st_ensure_partitions_all(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_ensure_partitions_all() RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
  PERFORM st_ensure_partitions('usage_records', 'month', 1, 3);
  PERFORM st_ensure_partitions('request_meters', 'day', 3, 14);
  PERFORM st_ensure_partitions('listing_stats_5m', 'day', 3, 14);
END $$;


--
-- Name: st_forbid_update_delete(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_forbid_update_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  RAISE EXCEPTION '% 是只追加的账务表，禁止 %；改错请写冲正记录', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END $$;


--
-- Name: st_system_settings_default(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_system_settings_default() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.default_value IS NULL THEN
    NEW.default_value := NEW.value;
  END IF;
  RETURN NEW;
END $$;


--
-- Name: st_touch_updated_at(); Type: FUNCTION; Schema: -; Owner: -
--

CREATE FUNCTION st_touch_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  NEW.updated_at := now();
  RETURN NEW;
END $$;


SET LOCAL default_tablespace = '';

SET LOCAL default_table_access_method = heap;

--
-- Name: account_group_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_group_events (
    id bigint NOT NULL,
    group_id bigint NOT NULL,
    action text NOT NULL,
    node_kind smallint,
    node_id bigint,
    detail jsonb DEFAULT '{}'::jsonb NOT NULL,
    actor_type smallint NOT NULL,
    actor_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: account_group_members; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_group_members (
    node_kind smallint NOT NULL,
    node_id bigint NOT NULL,
    group_id bigint NOT NULL,
    joined_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT account_group_members_node_kind_check CHECK ((node_kind = ANY (ARRAY[1, 2])))
);


--
-- Name: account_group_state; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_group_state (
    id smallint NOT NULL,
    watermark timestamp with time zone,
    last_full_at timestamp with time zone,
    last_full_nodes integer,
    last_full_groups integer,
    CONSTRAINT account_group_state_id_check CHECK ((id = 1))
);


--
-- Name: account_group_trades; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_group_trades (
    usage_record_id bigint NOT NULL,
    entry_id bigint NOT NULL,
    listing_id bigint NOT NULL,
    bucket_start timestamp with time zone NOT NULL,
    tokens bigint NOT NULL,
    seller_id bigint NOT NULL,
    buyer_id bigint NOT NULL,
    group_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: account_groups; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_groups (
    id bigint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    user_count integer DEFAULT 0 NOT NULL,
    staff_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    dissolved_at timestamp with time zone,
    CONSTRAINT account_groups_status_check CHECK ((status = ANY (ARRAY[1, 2])))
);


--
-- Name: account_signal_exclusions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_signal_exclusions (
    signal_key text NOT NULL,
    category text NOT NULL,
    reason text NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: account_suspects; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE account_suspects (
    id bigint NOT NULL,
    user_a bigint NOT NULL,
    user_b bigint NOT NULL,
    score integer NOT NULL,
    evidence jsonb DEFAULT '[]'::jsonb NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    dismissed_score integer,
    decided_by bigint,
    decided_at timestamp with time zone,
    decision_note text,
    detected_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT account_suspects_check CHECK ((user_a < user_b))
);


--
-- Name: COLUMN account_suspects.status; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN account_suspects.status IS '1 待确认 2 已确认（并组）3 已驳回（含确认后被撤销）4 已失效（系统自动）';


--
-- Name: acct_days; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE acct_days (
    day date NOT NULL,
    cutoff timestamp with time zone NOT NULL,
    partial boolean NOT NULL,
    vouchers integer NOT NULL,
    lines integer NOT NULL,
    debit bigint NOT NULL,
    credit bigint NOT NULL,
    source_rows bigint NOT NULL,
    generated_by bigint,
    generated_at timestamp with time zone NOT NULL,
    check_ok boolean,
    check_detail jsonb,
    checked_at timestamp with time zone,
    CONSTRAINT acct_days_check CHECK ((debit = credit))
);


--
-- Name: TABLE acct_days; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE acct_days IS 'D49 会计分录按天生成的记录；删一行级联删当天的凭证与分录（重新生成 = 先删后算）';


--
-- Name: acct_month_exports; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE acct_month_exports (
    month date NOT NULL,
    ready_at timestamp with time zone NOT NULL,
    vouchers integer NOT NULL,
    debit bigint NOT NULL,
    credit bigint NOT NULL,
    balanced boolean NOT NULL,
    format text NOT NULL,
    exported_at timestamp with time zone,
    exported_by bigint,
    exported_format text,
    stale_at timestamp with time zone,
    stale_days jsonb DEFAULT '[]'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT acct_month_exports_check CHECK ((debit = credit))
);


--
-- Name: TABLE acct_month_exports; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE acct_month_exports IS 'D57 Z36 月度凭证导出包：系统不锁月，导出后再重新生成该月记「导出后有改动，须整月重导」';


--
-- Name: acct_subjects; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE acct_subjects (
    role text NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    category smallint NOT NULL,
    direction smallint NOT NULL,
    sort integer NOT NULL,
    note text NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT acct_subjects_category_check CHECK (((category >= 1) AND (category <= 5))),
    CONSTRAINT acct_subjects_direction_check CHECK ((direction = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE acct_subjects; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE acct_subjects IS 'D49 平台会计科目：role 固定（生成规则用），code / name 财务可在管理端改；改了不用重新生成凭证（导出时按当前代码、名称）';


--
-- Name: acct_voucher_lines; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE acct_voucher_lines (
    id bigint NOT NULL,
    voucher_id bigint NOT NULL,
    line_no smallint NOT NULL,
    role text NOT NULL,
    memo text NOT NULL,
    debit bigint NOT NULL,
    credit bigint NOT NULL,
    CONSTRAINT acct_voucher_lines_check CHECK (((debit = 0) <> (credit = 0))),
    CONSTRAINT acct_voucher_lines_credit_check CHECK ((credit >= 0)),
    CONSTRAINT acct_voucher_lines_debit_check CHECK ((debit >= 0))
);


--
-- Name: acct_vouchers; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE acct_vouchers (
    id bigint NOT NULL,
    day date NOT NULL,
    biz_type smallint NOT NULL,
    summary text NOT NULL,
    debit bigint NOT NULL,
    credit bigint NOT NULL,
    source_rows integer NOT NULL,
    CONSTRAINT acct_vouchers_biz_type_check CHECK (((biz_type >= 1) AND (biz_type <= 30))),
    CONSTRAINT acct_vouchers_check CHECK ((debit = credit))
);


--
-- Name: adjustments; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE adjustments (
    id bigint NOT NULL,
    target_type smallint NOT NULL,
    target_id bigint NOT NULL,
    ledger smallint NOT NULL,
    amount bigint NOT NULL,
    reason text NOT NULL,
    applicant_id bigint NOT NULL,
    reviewer_id bigint,
    status smallint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    review_note text,
    voucher_keys text[] DEFAULT '{}'::text[] NOT NULL,
    CONSTRAINT adjustments_amount_check CHECK ((amount <> 0)),
    CONSTRAINT adjustments_status_check CHECK ((status = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT adjustments_target_type_check CHECK ((target_type = ANY (ARRAY[1, 2])))
);


--
-- Name: COLUMN adjustments.voucher_keys; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN adjustments.voucher_keys IS '调账凭证对象键（后台上传的文件，0–3 个）';


--
-- Name: agreement_render_params; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE agreement_render_params (
    sha256 text NOT NULL,
    params jsonb NOT NULL,
    first_used_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE agreement_render_params; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE agreement_render_params IS '00 D71（10）协议渲染参数快照（运营主体 + 补充条款），签署时去重写入，只追加；与模板文件一起可复现签署人看到的正文';


--
-- Name: agreement_signatures; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE agreement_signatures (
    id bigint NOT NULL,
    agreement_id bigint NOT NULL,
    user_id bigint NOT NULL,
    signed_at timestamp with time zone DEFAULT now() NOT NULL,
    ip inet,
    user_agent text,
    content_sha256 text,
    summary_version text,
    render_params_sha256 text,
    CONSTRAINT agreement_signatures_summary_version_check CHECK (((summary_version IS NULL) OR ((length(summary_version) >= 1) AND (length(summary_version) <= 32))))
);


--
-- Name: COLUMN agreement_signatures.content_sha256; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN agreement_signatures.content_sha256 IS '00 D71：签署的那一版正文的 SHA-256（插入时触发器从 agreements 带上）';


--
-- Name: COLUMN agreement_signatures.summary_version; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN agreement_signatures.summary_version IS '00 D71：签署时页面展示的协议摘要（重点条款提示）版本；旧记录为空';


--
-- Name: COLUMN agreement_signatures.render_params_sha256; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN agreement_signatures.render_params_sha256 IS '00 D71（10）：签署时的渲染参数快照（agreement_render_params）；本迁移之前的签署为空';


--
-- Name: agreements; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE agreements (
    id bigint NOT NULL,
    kind smallint NOT NULL,
    version text NOT NULL,
    content_key text NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    content_sha256 text,
    render_params_sha256 text
);


--
-- Name: COLUMN agreements.content_sha256; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN agreements.content_sha256 IS '00 D71：协议正文文件的 SHA-256（files.sha256）；开发环境 seed 的占位正文没有 files 行，为空';


--
-- Name: COLUMN agreements.render_params_sha256; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN agreements.render_params_sha256 IS '00 D71（10）：登记版本时的渲染参数快照（运营主体 + 补充条款）；正文按它渲染，改系统设置只影响之后登记的新版本';


--
-- Name: announcements; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE announcements (
    id bigint NOT NULL,
    title text NOT NULL,
    body text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    publish_at timestamp with time zone,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    published_at timestamp with time zone,
    withdrawn_at timestamp with time zone,
    CONSTRAINT announcements_status_ck CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: api_key_disclosure_acks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE api_key_disclosure_acks (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    disclosure_code text NOT NULL,
    disclosure_version text DEFAULT ''::text NOT NULL,
    api_key_id bigint,
    ip inet,
    user_agent text,
    acked_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: api_keys; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE api_keys (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    name text NOT NULL,
    key_hash bytea NOT NULL,
    key_prefix text NOT NULL,
    key_tail text NOT NULL,
    engine_key_hash text,
    quota_limit bigint,
    quota_used bigint DEFAULT 0 NOT NULL,
    model_scope text[],
    ip_allowlist cidr[],
    route_source smallint DEFAULT 1 NOT NULL,
    expires_at timestamp with time zone,
    last_used_at timestamp with time zone,
    status smallint DEFAULT 1 NOT NULL,
    created_via smallint DEFAULT 1 NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    remark text,
    max_concurrency integer,
    custom_routes jsonb,
    route_prefs jsonb,
    quota_period smallint DEFAULT 0 NOT NULL,
    period_limit_micros bigint,
    rpm_limit integer,
    tpm_limit integer,
    alert_thresholds_ppm integer[] DEFAULT '{800000,1000000}'::integer[] NOT NULL,
    project_id bigint,
    platform_locked_at timestamp with time zone,
    platform_lock_reason text,
    CONSTRAINT api_keys_period_limit_micros_check CHECK (((period_limit_micros IS NULL) OR (period_limit_micros > 0))),
    CONSTRAINT api_keys_quota_limit_check CHECK (((quota_limit IS NULL) OR (quota_limit >= 0))),
    CONSTRAINT api_keys_quota_period_check CHECK (((quota_period >= 0) AND (quota_period <= 3))),
    CONSTRAINT api_keys_route_source_check CHECK ((route_source = ANY (ARRAY[1, 2]))),
    CONSTRAINT api_keys_rpm_limit_check CHECK (((rpm_limit IS NULL) OR (rpm_limit > 0))),
    CONSTRAINT api_keys_status_check CHECK ((status = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT api_keys_tpm_limit_check CHECK (((tpm_limit IS NULL) OR (tpm_limit > 0)))
);


--
-- Name: COLUMN api_keys.engine_key_hash; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN api_keys.engine_key_hash IS '弃用（00 A41：平台 Key 不注册进引擎），不再写入';


--
-- Name: COLUMN api_keys.ip_allowlist; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN api_keys.ip_allowlist IS 'D41 IP 白名单（NULL 不限；规范化后的 CIDR，最多 50 条）';


--
-- Name: COLUMN api_keys.max_concurrency; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN api_keys.max_concurrency IS 'D41 单 Key 在途请求上限（NULL 不单独限制；与账号级余额并发取更严）';


--
-- Name: COLUMN api_keys.custom_routes; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN api_keys.custom_routes IS 'D40 Key 级自定义路由（NULL = 平台智能路由）：[{model, fallback, targets:[{listing_id, priority, weight}]}]';


--
-- Name: COLUMN api_keys.route_prefs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN api_keys.route_prefs IS 'Key 级路由偏好（00 A391）：键同 routing_prefs.route_prefs，出现的项覆盖账号级';


--
-- Name: asset_probe_tasks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE asset_probe_tasks (
    id bigint NOT NULL,
    asset_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    lease_until timestamp with time zone,
    result jsonb,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    purpose smallint DEFAULT 1 NOT NULL,
    listing_ids bigint[],
    outcome jsonb,
    CONSTRAINT asset_probe_tasks_purpose_check CHECK ((purpose = ANY (ARRAY[1, 2]))),
    CONSTRAINT asset_probe_tasks_status_check CHECK (((status >= 1) AND (status <= 4)))
);


--
-- Name: COLUMN asset_probe_tasks.purpose; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN asset_probe_tasks.purpose IS '1 上架检测 2 恢复上架前连通检测（00 A389）';


--
-- Name: COLUMN asset_probe_tasks.listing_ids; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN asset_probe_tasks.listing_ids IS 'purpose = 2：要恢复的挂牌（00 A389）';


--
-- Name: COLUMN asset_probe_tasks.outcome; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN asset_probe_tasks.outcome IS 'purpose = 2：恢复结果 resumed / skipped / reason（00 A389）';


--
-- Name: asset_versions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE asset_versions (
    id bigint NOT NULL,
    asset_id bigint NOT NULL,
    version_no integer NOT NULL,
    snapshot jsonb NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: assets; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE assets (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    type smallint DEFAULT 1 NOT NULL,
    name text NOT NULL,
    summary text,
    base_url text NOT NULL,
    base_host text NOT NULL,
    base_port integer DEFAULT 443 NOT NULL,
    resolved_ips inet[],
    protocol smallint DEFAULT 1 NOT NULL,
    source_tag smallint DEFAULT 2 NOT NULL,
    endpoint_id bigint,
    api_key_cipher bytea NOT NULL,
    dek_wrapped bytea NOT NULL,
    kek_version text NOT NULL,
    api_key_fingerprint text NOT NULL,
    source_note text,
    current_version_id bigint,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    timeout_sec integer DEFAULT 600 NOT NULL,
    stream_timeout_sec integer DEFAULT 60 NOT NULL,
    key_destroyed_at timestamp with time zone,
    pending_kind smallint,
    pending_full boolean DEFAULT false NOT NULL,
    pending_version_id bigint,
    pending_key_cipher bytea,
    pending_dek_wrapped bytea,
    pending_kek_version text,
    pending_key_fingerprint text,
    pending_base_url text,
    pending_base_host text,
    pending_base_port integer,
    pending_resolved_ips inet[],
    pending_source_tag smallint,
    pending_endpoint_id bigint,
    pending_requested_at timestamp with time zone,
    proxy_scheme smallint,
    proxy_host text,
    proxy_port integer,
    proxy_user_set boolean DEFAULT false NOT NULL,
    proxy_sealed bytea,
    proxy_rev integer DEFAULT 0 NOT NULL,
    pending_proxy_scheme smallint,
    pending_proxy_host text,
    pending_proxy_port integer,
    pending_proxy_user_set boolean DEFAULT false NOT NULL,
    pending_proxy_sealed bytea,
    pending_proxy_clear boolean DEFAULT false NOT NULL,
    egress_line text,
    responses_native boolean DEFAULT false NOT NULL,
    platform_id bigint,
    group_name text,
    group_note text,
    upstream_group_ref bigint,
    cost_mult_ppm bigint,
    cost_peak_ppm bigint DEFAULT 1000000 NOT NULL,
    cost_source smallint,
    cost_manual boolean DEFAULT false NOT NULL,
    cost_checked_at timestamp with time zone,
    cost_anomaly_change_id bigint,
    sync_state smallint DEFAULT 0 NOT NULL,
    sync_next_at timestamp with time zone,
    sync_unsupported_until timestamp with time zone,
    sync_obs_mult_ppm bigint,
    sync_obs_peak_ppm bigint,
    sync_obs_at timestamp with time zone,
    sync_obs_same_reads integer DEFAULT 0 NOT NULL,
    sync_today_day date,
    sync_today_cost_nano bigint,
    sync_today_actual_nano bigint,
    sync_ratio_dev_windows smallint DEFAULT 0 NOT NULL,
    sync_key_fp text,
    sync_decrypt_day date,
    sync_decrypt_count integer DEFAULT 0 NOT NULL,
    quota_remaining_nano bigint,
    quota_limit_nano bigint,
    import_model_map jsonb DEFAULT '{}'::jsonb NOT NULL,
    cost_markup_ppm bigint,
    CONSTRAINT assets_base_host_check CHECK ((base_host = lower(base_host))),
    CONSTRAINT assets_base_url_check CHECK ((base_url ~ '^https?://[^/]+'::text)),
    CONSTRAINT assets_check CHECK (((source_tag = 1) = (endpoint_id IS NOT NULL))),
    CONSTRAINT assets_cost_markup_ppm_check CHECK (((cost_markup_ppm IS NULL) OR ((cost_markup_ppm >= 0) AND (cost_markup_ppm <= 10000000)))),
    CONSTRAINT assets_cost_mult_ppm_check CHECK (((cost_mult_ppm IS NULL) OR ((cost_mult_ppm >= 1) AND (cost_mult_ppm <= 100000000)))),
    CONSTRAINT assets_cost_peak_ppm_check CHECK (((cost_peak_ppm >= 1000000) AND (cost_peak_ppm <= 100000000))),
    CONSTRAINT assets_cost_source_check CHECK ((cost_source = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT assets_egress_line_chk CHECK ((egress_line IS NULL)),
    CONSTRAINT assets_group_name_check CHECK (((group_name IS NULL) OR ((char_length(group_name) >= 1) AND (char_length(group_name) <= 24)))),
    CONSTRAINT assets_group_note_check CHECK (((group_note IS NULL) OR (char_length(group_note) <= 200))),
    CONSTRAINT assets_pending_chk CHECK (((pending_kind IS NULL) = (pending_version_id IS NULL))),
    CONSTRAINT assets_pending_kind_chk CHECK ((pending_kind = ANY (ARRAY[3, 4, 5]))),
    CONSTRAINT assets_pending_proxy_chk CHECK ((((pending_proxy_scheme IS NULL) = (pending_proxy_host IS NULL)) AND ((pending_proxy_host IS NULL) = (pending_proxy_port IS NULL)) AND ((pending_proxy_port IS NULL) = (pending_proxy_sealed IS NULL)) AND ((pending_proxy_sealed IS NOT NULL) OR (NOT pending_proxy_user_set)) AND (NOT (pending_proxy_clear AND (pending_proxy_sealed IS NOT NULL))) AND (COALESCE((pending_kind = 5), false) = ((pending_proxy_sealed IS NOT NULL) OR pending_proxy_clear)))),
    CONSTRAINT assets_pending_proxy_port_check CHECK (((pending_proxy_port >= 1) AND (pending_proxy_port <= 65535))),
    CONSTRAINT assets_pending_proxy_scheme_check CHECK ((pending_proxy_scheme = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT assets_pending_source_tag_check CHECK ((pending_source_tag = ANY (ARRAY[1, 2]))),
    CONSTRAINT assets_platform_group_chk CHECK (((platform_id IS NULL) OR (group_name IS NOT NULL))),
    CONSTRAINT assets_protocol_check CHECK ((protocol = ANY (ARRAY[1, 2]))),
    CONSTRAINT assets_proxy_chk CHECK ((((proxy_scheme IS NULL) = (proxy_host IS NULL)) AND ((proxy_host IS NULL) = (proxy_port IS NULL)) AND ((proxy_port IS NULL) = (proxy_sealed IS NULL)) AND ((proxy_sealed IS NOT NULL) OR (NOT proxy_user_set)))),
    CONSTRAINT assets_proxy_port_check CHECK (((proxy_port >= 1) AND (proxy_port <= 65535))),
    CONSTRAINT assets_proxy_scheme_check CHECK ((proxy_scheme = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT assets_source_tag_check CHECK ((source_tag = ANY (ARRAY[1, 2]))),
    CONSTRAINT assets_stream_timeout_sec_check CHECK (((stream_timeout_sec >= 1) AND (stream_timeout_sec <= 600))),
    CONSTRAINT assets_sync_state_check CHECK (((sync_state >= 0) AND (sync_state <= 4))),
    CONSTRAINT assets_timeout_sec_check CHECK (((timeout_sec >= 1) AND (timeout_sec <= 600))),
    CONSTRAINT assets_type_check CHECK ((type = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: COLUMN assets.proxy_scheme; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN assets.proxy_scheme IS '卖家出站代理类型 1 http 2 https 3 socks5；NULL 直连平台出口（D17）';


--
-- Name: COLUMN assets.proxy_sealed; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN assets.proxy_sealed IS 'egress 公钥封装的代理配置（platform/sealbox），只有 egress 能解';


--
-- Name: COLUMN assets.egress_line; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN assets.egress_line IS '预留：平台出口线路，一期恒为 NULL（D17）';


--
-- Name: COLUMN assets.responses_native; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN assets.responses_native IS '上游原生支持 OpenAI Responses API（/responses）：网关对 /v1/responses 直通；否则转成 chat/completions（00 A390）';


--
-- Name: COLUMN assets.cost_markup_ppm; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN assets.cost_markup_ppm IS '分组级加价比例（ppm）；NULL = 用上游平台的 markup_ppm';


--
-- Name: audit_chain_roots; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE audit_chain_roots (
    day date NOT NULL,
    first_seq bigint,
    last_seq bigint DEFAULT 0 NOT NULL,
    row_count integer DEFAULT 0 NOT NULL,
    root_hash text NOT NULL,
    computed_at timestamp with time zone NOT NULL,
    storage_key text,
    storage_sha256 text,
    stored_at timestamp with time zone
);


--
-- Name: TABLE audit_chain_roots; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE audit_chain_roots IS '审计哈希链每日根哈希（00 A390）：写入对象存储（生产 WORM）供事后自证；只允许回填一次 storage_*';


--
-- Name: audit_logs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE audit_logs (
    id bigint NOT NULL,
    actor_type smallint NOT NULL,
    actor_id bigint,
    action text NOT NULL,
    object_type text NOT NULL,
    object_id text NOT NULL,
    before jsonb,
    after jsonb,
    ip inet,
    user_agent text,
    request_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    auto_rule text,
    auto_rule_version integer,
    auto_basis jsonb,
    chain_seq bigint,
    sealed_at timestamp with time zone,
    prev_hash text,
    hash text
);


--
-- Name: COLUMN audit_logs.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN audit_logs.auto_rule IS 'D50 系统自动动作的规则名（为空 = 人工或非规则动作）';


--
-- Name: COLUMN audit_logs.chain_seq; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN audit_logs.chain_seq IS '哈希链序号（从 1 连续递增，上链时分配；空 = 尚未上链，00 A390）';


--
-- Name: COLUMN audit_logs.sealed_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN audit_logs.sealed_at IS '上链时间；每日根哈希按它的北京日期归属（00 A390）';


--
-- Name: COLUMN audit_logs.prev_hash; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN audit_logs.prev_hash IS '上一条（chain_seq − 1）的 hash；第一条为 64 个 0（00 A390）';


--
-- Name: COLUMN audit_logs.hash; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN audit_logs.hash IS 'sha256(规范串 ‖ prev_hash) 十六进制；规范串见 server/internal/platform/audit/chain.go（00 A390）';


--
-- Name: auto_actions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE auto_actions (
    id bigint NOT NULL,
    rule text NOT NULL,
    rule_version integer NOT NULL,
    object_type text NOT NULL,
    object_id text NOT NULL,
    repeat_key text NOT NULL,
    user_id bigint,
    outcome smallint NOT NULL,
    amount bigint DEFAULT 0 NOT NULL,
    fund boolean DEFAULT false NOT NULL,
    breaker_group text,
    basis jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    sampled_at timestamp with time zone,
    checked_by bigint,
    checked_at timestamp with time zone,
    check_result smallint,
    check_note text,
    CONSTRAINT auto_actions_amount_check CHECK ((amount >= 0)),
    CONSTRAINT auto_actions_basis_check CHECK ((jsonb_typeof(basis) = 'object'::text)),
    CONSTRAINT auto_actions_check CHECK (((check_result IS NULL) OR ((sampled_at IS NOT NULL) AND (checked_at IS NOT NULL) AND (checked_by IS NOT NULL)))),
    CONSTRAINT auto_actions_check_result_check CHECK ((check_result = ANY (ARRAY[1, 2]))),
    CONSTRAINT auto_actions_outcome_check CHECK ((outcome = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE auto_actions; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE auto_actions IS 'D50 系统自动动作记录：反复出现计数、资金类抽查、单日熔断共用';


--
-- Name: auto_breaker_trips; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE auto_breaker_trips (
    breaker_group text NOT NULL,
    day date NOT NULL,
    total bigint NOT NULL,
    cap bigint NOT NULL,
    tripped_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE auto_breaker_trips; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE auto_breaker_trips IS 'D50 资金类自动处理单日熔断：当天其余单子转人工，第二天自动恢复';


--
-- Name: auto_review_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE auto_review_requests (
    id bigint NOT NULL,
    request_no text NOT NULL,
    user_id bigint NOT NULL,
    rule text NOT NULL,
    object_type text NOT NULL,
    object_id text NOT NULL,
    auto_action_id bigint,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    handler_id bigint,
    conclusion text,
    handled_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT auto_review_requests_check CHECK (((status = 1) OR ((handler_id IS NOT NULL) AND (conclusion IS NOT NULL) AND (handled_at IS NOT NULL)))),
    CONSTRAINT auto_review_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE auto_review_requests; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE auto_review_requests IS 'D50 用户对系统自动不利结论申请人工复核（方案第 2 节第 9 条）';


--
-- Name: auto_sample_runs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE auto_sample_runs (
    week_start date NOT NULL,
    candidates integer NOT NULL,
    sampled integer NOT NULL,
    ratio_ppm bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE auto_sample_runs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE auto_sample_runs IS 'D50 每周资金类自动处理抽查的记录（每周只抽一次）';


--
-- Name: bank_export_batches; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE bank_export_batches (
    id bigint NOT NULL,
    batch_no text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    item_count integer NOT NULL,
    total_amount bigint NOT NULL,
    format_name text DEFAULT ''::text NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    ready_at timestamp with time zone,
    error text,
    content bytea,
    content_sha256 text,
    purged_at timestamp with time zone,
    download_count integer DEFAULT 0 NOT NULL,
    last_downloaded_at timestamp with time zone,
    canceled_by bigint,
    canceled_at timestamp with time zone,
    cancel_reason text,
    cancel_requested_by bigint,
    cancel_requested_at timestamp with time zone,
    cancel_request_reason text,
    CONSTRAINT bank_export_batches_status_check CHECK (((status >= 1) AND (status <= 4)))
);


--
-- Name: COLUMN bank_export_batches.content; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN bank_export_batches.content IS 'D59 代发文件（含收款账号全号）；生产 worker 没有对象存储，暂存这里，bank_export_retention_hours 后清空';


--
-- Name: COLUMN bank_export_batches.cancel_requested_by; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN bank_export_batches.cancel_requested_by IS 'D59 A277（2） 已下载批次的作废申请人；另一名财务或超管确认后才作废（防已交网银的批次被作废重导、同一笔付两次）';


--
-- Name: bank_export_items; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE bank_export_items (
    id bigint NOT NULL,
    batch_id bigint NOT NULL,
    seq integer NOT NULL,
    source_type smallint NOT NULL,
    source_id bigint NOT NULL,
    ref_no text NOT NULL,
    amount bigint NOT NULL,
    holder_name text NOT NULL,
    bank_name text NOT NULL,
    account_kind smallint NOT NULL,
    account_tail text NOT NULL,
    payout_account_id bigint NOT NULL,
    account_hash text,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    canceled_after_download boolean DEFAULT false NOT NULL,
    CONSTRAINT bank_export_items_amount_check CHECK ((amount > 0)),
    CONSTRAINT bank_export_items_source_type_check CHECK ((source_type = ANY (ARRAY[1, 2])))
);


--
-- Name: COLUMN bank_export_items.canceled_after_download; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN bank_export_items.canceled_after_download IS 'D59 A277（2） 这一笔所在批次下载后被作废：重新导出前要财务确认已在网银核对没付过；登记付款失败后清掉';


--
-- Name: bank_import_rows; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE bank_import_rows (
    id bigint NOT NULL,
    import_id bigint NOT NULL,
    kind smallint NOT NULL,
    line_no integer NOT NULL,
    serial text NOT NULL,
    txn_date date,
    amount bigint NOT NULL,
    account_tail text DEFAULT ''::text NOT NULL,
    account_hash text,
    counter_name text DEFAULT ''::text NOT NULL,
    memo text DEFAULT ''::text NOT NULL,
    result_ok boolean DEFAULT true NOT NULL,
    fail_reason text,
    ref_type text,
    ref_id bigint,
    ref_no text,
    state smallint NOT NULL,
    reason text,
    error text,
    consumed boolean DEFAULT false NOT NULL,
    handled_by bigint,
    handled_at timestamp with time zone,
    handle_note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    blocks_manual boolean DEFAULT false NOT NULL,
    CONSTRAINT bank_import_rows_state_check CHECK (((state >= 1) AND (state <= 9)))
);


--
-- Name: COLUMN bank_import_rows.consumed; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN bank_import_rows.consumed IS 'D59 这一行已用于登记（付款登记、对公入账经办、补单）；同一类文件里同一流水号只能用一次';


--
-- Name: COLUMN bank_import_rows.blocks_manual; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN bank_import_rows.blocks_manual IS 'D59 A277（3） 回单收款账号全号或户名与记录不符：这张单子在原页面也不能登记已付，直到登记付款失败或超管核实后标不处理';


--
-- Name: bank_imports; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE bank_imports (
    id bigint NOT NULL,
    import_no text NOT NULL,
    kind smallint NOT NULL,
    file_name text DEFAULT ''::text NOT NULL,
    object_key text NOT NULL,
    file_sha256 text NOT NULL,
    format_name text DEFAULT ''::text NOT NULL,
    row_count integer NOT NULL,
    total_amount bigint NOT NULL,
    declared_count integer,
    declared_total bigint,
    status smallint DEFAULT 1 NOT NULL,
    uploaded_by bigint NOT NULL,
    submitted_by bigint,
    submitted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT bank_imports_kind_check CHECK ((kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT bank_imports_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: buyer_bill_runs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE buyer_bill_runs (
    month date NOT NULL,
    bills integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE buyer_bill_runs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE buyer_bill_runs IS 'D60 Z37 每月账单生成记录（任务 billing.buyer_bills 防重）';


--
-- Name: buyer_bills; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE buyer_bills (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    month date NOT NULL,
    req_n bigint DEFAULT 0 NOT NULL,
    consumed bigint DEFAULT 0 NOT NULL,
    gift bigint DEFAULT 0 NOT NULL,
    returned bigint DEFAULT 0 NOT NULL,
    invoiceable bigint DEFAULT 0 NOT NULL,
    generated_at timestamp with time zone NOT NULL,
    refreshed_at timestamp with time zone NOT NULL,
    invoice_status smallint DEFAULT 0 NOT NULL,
    invoice_type smallint,
    invoice_amount bigint,
    invoice_title jsonb,
    requested_at timestamp with time zone,
    export_batch text,
    exported_at timestamp with time zone,
    exported_by bigint,
    issued_at timestamp with time zone,
    issued_by bigint,
    invoice_no text,
    invoice_file_id bigint,
    return_reason text,
    returned_at timestamp with time zone,
    returned_by bigint,
    red_needed bigint DEFAULT 0 NOT NULL,
    red_flagged_at timestamp with time zone,
    red_done_at timestamp with time zone,
    red_done_by bigint,
    red_note text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT buyer_bills_check CHECK (((invoice_status = 0) OR (invoice_amount IS NOT NULL))),
    CONSTRAINT buyer_bills_check1 CHECK (((invoice_status <> 3) OR ((invoice_no IS NOT NULL) AND (issued_at IS NOT NULL)))),
    CONSTRAINT buyer_bills_invoice_type_check CHECK ((invoice_type = ANY (ARRAY[1, 2]))),
    CONSTRAINT buyer_bills_month_check CHECK ((EXTRACT(day FROM month) = (1)::numeric))
);


--
-- Name: TABLE buyer_bills; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE buyer_bills IS 'D60 Z37 / T-B10 买家月度账单与开票申请（开具保留人工，口径待税务师确认）';


--
-- Name: COLUMN buyer_bills.invoice_status; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN buyer_bills.invoice_status IS '0 未申请 1 已申请 2 已导出 3 已开具 4 已退回 5 已冲红作废（开具后可开票金额退到 0，A293）';


--
-- Name: buyer_webhooks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE buyer_webhooks (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    url text NOT NULL,
    events text[] DEFAULT '{}'::text[] NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    secret_salt bytea NOT NULL,
    secret_tail text NOT NULL,
    remark text,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT buyer_webhooks_remark_check CHECK (((remark IS NULL) OR (length(remark) <= 100))),
    CONSTRAINT buyer_webhooks_url_check CHECK ((length(url) <= 500))
);


--
-- Name: catalog_gap_sellers; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE catalog_gap_sellers (
    name text NOT NULL,
    seller_id bigint NOT NULL,
    occurrences bigint NOT NULL,
    requested boolean NOT NULL,
    request_note text,
    first_seen_at timestamp with time zone NOT NULL,
    last_seen_at timestamp with time zone NOT NULL
);


--
-- Name: catalog_gaps; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE catalog_gaps (
    name text NOT NULL,
    status smallint NOT NULL,
    occurrences bigint NOT NULL,
    requested boolean NOT NULL,
    first_seen_at timestamp with time zone NOT NULL,
    last_seen_at timestamp with time zone NOT NULL,
    model_code text,
    handled_by bigint,
    handled_at timestamp with time zone,
    note text,
    CONSTRAINT catalog_gaps_name_check CHECK (((name = lower(name)) AND ((length(name) >= 1) AND (length(name) <= 200)))),
    CONSTRAINT catalog_gaps_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE catalog_gaps; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE catalog_gaps IS 'D61 Z05 目录缺口：卖家检测接口发现、目录里没有的模型名（含卖家申请加入目录）；只读汇总，系统不自动建模型';


--
-- Name: channel_secrets; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE channel_secrets (
    channel text NOT NULL,
    field text NOT NULL,
    cipher bytea NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT channel_secrets_channel_check CHECK ((channel = ANY (ARRAY['sms'::text, 'wechat_pay'::text, 'alipay'::text, 'robots'::text, 'guard'::text, 'email'::text]))),
    CONSTRAINT channel_secrets_field_check CHECK ((field ~ '^[a-z][a-z0-9_]{0,39}$'::text))
);


--
-- Name: TABLE channel_secrets; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE channel_secrets IS '00 D78 后台配置的渠道密钥：只有密文（用途 channel_secret，api、worker 能解，probe 不能），管理端只写不读';


--
-- Name: COLUMN channel_secrets.cipher; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN channel_secrets.cipher IS 'crypto.Sealed.Pack()，AAD = channel_secret:<channel>:<field>';


--
-- Name: cloud_credentials; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE cloud_credentials (
    id bigint NOT NULL,
    provider text NOT NULL,
    name text NOT NULL,
    access_key_id text NOT NULL,
    secret_cipher bytea NOT NULL,
    created_by bigint,
    updated_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT cloud_credentials_access_key_id_check CHECK ((access_key_id ~ '^[A-Za-z0-9]{16,64}$'::text)),
    CONSTRAINT cloud_credentials_check CHECK (((deleted_at IS NOT NULL) OR (octet_length(secret_cipher) > 0))),
    CONSTRAINT cloud_credentials_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 40))),
    CONSTRAINT cloud_credentials_provider_check CHECK ((provider = 'aliyun'::text))
);


--
-- Name: TABLE cloud_credentials; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE cloud_credentials IS '访问凭证库：渠道从这里选 AccessKey；Secret 只有密文（用途 channel_secret），管理端查看要当场两步验证';


--
-- Name: concentration_clearances; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE concentration_clearances (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    buyer_id bigint NOT NULL,
    source smallint NOT NULL,
    source_id bigint NOT NULL,
    amount bigint NOT NULL,
    applicant_id bigint,
    reviewer_id bigint NOT NULL,
    decided_at timestamp with time zone NOT NULL,
    used_amount bigint DEFAULT 0 NOT NULL,
    used_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT concentration_clearances_amount_check CHECK ((amount > 0)),
    CONSTRAINT concentration_clearances_source_check CHECK ((source = ANY (ARRAY[1, 2]))),
    CONSTRAINT concentration_clearances_used_amount_check CHECK ((used_amount >= 0))
);


--
-- Name: TABLE concentration_clearances; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE concentration_clearances IS 'D59 Z15 集中度人工复核放行结论（按买卖对）；30 天内同一买卖对、无新关联信号、本笔 ≤ 1.5 倍、累计 ≤ 3 倍时系统引用它自动放行';


--
-- Name: concentration_whitelist; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE concentration_whitelist (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    buyer_id bigint NOT NULL,
    statement_id bigint,
    review_note text,
    created_by bigint,
    reviewed_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone
);


--
-- Name: contact_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE contact_requests (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    topic text NOT NULL,
    page text NOT NULL,
    object_ref text,
    body text NOT NULL,
    status smallint NOT NULL,
    reply text,
    handled_by bigint,
    handled_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL,
    CONSTRAINT contact_requests_body_check CHECK (((length(body) >= 1) AND (length(body) <= 2000))),
    CONSTRAINT contact_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE contact_requests; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE contact_requests IS 'D61 T-S18 用户「联系平台」留言（自动带页面与对象编号）；status 1 待回复 2 已回复 3 已关闭';


--
-- Name: content_hit_view_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE content_hit_view_requests (
    id bigint NOT NULL,
    hit_id bigint NOT NULL,
    applicant bigint NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    reviewer bigint,
    review_note text,
    reviewed_at timestamp with time zone,
    expires_at timestamp with time zone,
    viewed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT content_hit_view_requests_check1 CHECK (((status = 1) = (reviewer IS NULL))),
    CONSTRAINT content_hit_view_requests_check2 CHECK (((status = 2) OR ((expires_at IS NULL) AND (viewed_at IS NULL)))),
    CONSTRAINT content_hit_view_requests_check3 CHECK (((status <> 2) OR (expires_at IS NOT NULL))),
    CONSTRAINT content_hit_view_requests_reason_check CHECK (((length(reason) >= 1) AND (length(reason) <= 500))),
    CONSTRAINT content_hit_view_requests_review_note_check CHECK (((review_note IS NULL) OR (length(review_note) <= 500))),
    CONSTRAINT content_hit_view_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE content_hit_view_requests; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE content_hit_view_requests IS '00 D74 第 11 条：查看命中正文的两人审批（申请人 ≠ 审批人；批准后有效期内可看一次）';


--
-- Name: content_hits; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE content_hits (
    id bigint NOT NULL,
    request_id text NOT NULL,
    call_id text,
    user_id bigint NOT NULL,
    api_key_id bigint,
    project_id bigint,
    model_code text NOT NULL,
    listing_id bigint,
    seller_id bigint,
    call_type smallint NOT NULL,
    is_stream boolean DEFAULT false NOT NULL,
    direction smallint NOT NULL,
    stage smallint NOT NULL,
    provider text NOT NULL,
    provider_request_id text,
    suggestion text NOT NULL,
    labels jsonb DEFAULT '[]'::jsonb NOT NULL,
    risk_level text,
    body_enc bytea,
    body_chars integer DEFAULT 0 NOT NULL,
    body_truncated boolean DEFAULT false NOT NULL,
    action smallint NOT NULL,
    client_ip inet,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    body_purge_at timestamp with time zone NOT NULL,
    body_purged_at timestamp with time zone,
    legal_hold_until timestamp with time zone,
    hold_reason text,
    hold_by bigint,
    status smallint DEFAULT 1 NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    note text,
    risk_event_id bigint,
    CONSTRAINT content_hits_action_check CHECK ((action = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT content_hits_body_chars_check CHECK ((body_chars >= 0)),
    CONSTRAINT content_hits_check CHECK (((body_purged_at IS NULL) OR (body_enc IS NULL))),
    CONSTRAINT content_hits_check1 CHECK (((status = 1) = (reviewed_at IS NULL))),
    CONSTRAINT content_hits_check2 CHECK (((legal_hold_until IS NULL) = (hold_reason IS NULL))),
    CONSTRAINT content_hits_direction_check CHECK ((direction = ANY (ARRAY[1, 2]))),
    CONSTRAINT content_hits_hold_reason_check CHECK (((hold_reason IS NULL) OR ((length(hold_reason) >= 1) AND (length(hold_reason) <= 500)))),
    CONSTRAINT content_hits_labels_check CHECK ((jsonb_typeof(labels) = 'array'::text)),
    CONSTRAINT content_hits_note_check CHECK (((note IS NULL) OR (length(note) <= 500))),
    CONSTRAINT content_hits_provider_check CHECK (((length(provider) >= 1) AND (length(provider) <= 32))),
    CONSTRAINT content_hits_provider_request_id_check CHECK (((provider_request_id IS NULL) OR (length(provider_request_id) <= 128))),
    CONSTRAINT content_hits_risk_level_check CHECK (((risk_level IS NULL) OR (risk_level = ANY (ARRAY['none'::text, 'low'::text, 'medium'::text, 'high'::text])))),
    CONSTRAINT content_hits_stage_check CHECK (((stage >= 1) AND (stage <= 4))),
    CONSTRAINT content_hits_status_check CHECK ((status = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT content_hits_suggestion_check CHECK ((suggestion = ANY (ARRAY['block'::text, 'mask'::text, 'watch'::text, 'pass'::text])))
);


--
-- Name: TABLE content_hits; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE content_hits IS '00 D74 内容安全命中与处置记录：正文只以 KMS 信封密文存在于 body_enc（用途 content_hit），6 个月后清除；元数据按 content_hit_meta_days（≥ 190 天）清除；法律保全期间不清除。命中正文不作争议证据';


--
-- Name: COLUMN content_hits.provider; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN content_hits.provider IS 'keyword = 平台敏感词库命中；aliyun = 阿里云 AI 安全护栏命中；fake = 开发假实现';


--
-- Name: COLUMN content_hits.labels; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN content_hits.labels IS '审核服务的标签代码数组（如 ["contraband"]；词库命中取词条分类），不含命中词与原文';


--
-- Name: COLUMN content_hits.body_enc; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN content_hits.body_enc IS 'crypto.Sealed.Pack()，AAD = content_hit:<csh_…>；明文 JSON {"input","output"}，只在两人审批通过后由 api 进程解密查看（写 kms.decrypt 审计）';


--
-- Name: content_safety_words; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE content_safety_words (
    id bigint NOT NULL,
    word text NOT NULL,
    category text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    note text,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT content_safety_words_category_check CHECK ((category = ANY (ARRAY['politics'::text, 'porn'::text, 'violence'::text, 'contraband'::text, 'fraud'::text, 'other'::text]))),
    CONSTRAINT content_safety_words_note_check CHECK (((note IS NULL) OR (length(note) <= 200))),
    CONSTRAINT content_safety_words_word_check CHECK (((length(word) >= 1) AND (length(word) <= 64)))
);


--
-- Name: TABLE content_safety_words; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE content_safety_words IS '00 D74 第 16 条 平台敏感词库：网关进程内多模式匹配，输入输出都查，每 60 秒重新加载启用的词；word 是规范化后的形式且唯一；分类即命中标签';


--
-- Name: coupon_batches; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE coupon_batches (
    id bigint NOT NULL,
    name text NOT NULL,
    amount bigint NOT NULL,
    total_count integer NOT NULL,
    redeemed_count integer DEFAULT 0 NOT NULL,
    valid_from timestamp with time zone NOT NULL,
    valid_to timestamp with time zone NOT NULL,
    new_users_only boolean DEFAULT false NOT NULL,
    new_user_days integer DEFAULT 30 NOT NULL,
    require_paid boolean DEFAULT true NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    note text,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    disabled_by bigint,
    disabled_at timestamp with time zone,
    disable_reason text,
    CONSTRAINT coupon_batches_amount_check CHECK ((amount > 0)),
    CONSTRAINT coupon_batches_check CHECK ((valid_to > valid_from)),
    CONSTRAINT coupon_batches_new_user_days_check CHECK (((new_user_days >= 1) AND (new_user_days <= 365))),
    CONSTRAINT coupon_batches_redeemed_count_check CHECK ((redeemed_count >= 0)),
    CONSTRAINT coupon_batches_status_check CHECK ((status = ANY (ARRAY[1, 2]))),
    CONSTRAINT coupon_batches_total_count_check CHECK (((total_count >= 1) AND (total_count <= 10000)))
);


--
-- Name: TABLE coupon_batches; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE coupon_batches IS '00 A390 兑换码批次（兑赠送余额：只能用于自营、不可退）';


--
-- Name: coupon_codes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE coupon_codes (
    id bigint NOT NULL,
    batch_id bigint NOT NULL,
    code_hash text NOT NULL,
    code_tail text NOT NULL,
    redeemed_by bigint,
    redeemed_at timestamp with time zone,
    CONSTRAINT coupon_codes_check CHECK (((redeemed_by IS NULL) = (redeemed_at IS NULL)))
);


--
-- Name: TABLE coupon_codes; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE coupon_codes IS '00 A390 兑换码：只存 SHA-256 与尾号，明文只在建批次时返回一次';


--
-- Name: coupon_denials; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE coupon_denials (
    id bigint NOT NULL,
    batch_id bigint NOT NULL,
    user_id bigint NOT NULL,
    reason text NOT NULL,
    evidence jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: disclosure_versions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE disclosure_versions (
    id bigint NOT NULL,
    code text NOT NULL,
    version text NOT NULL,
    content text NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: dispute_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE dispute_events (
    id bigint NOT NULL,
    dispute_id bigint NOT NULL,
    kind text NOT NULL,
    actor text NOT NULL,
    actor_id bigint,
    status smallint,
    note text,
    files text[] DEFAULT '{}'::text[] NOT NULL,
    admin_only boolean DEFAULT false NOT NULL,
    time_approx boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT dispute_events_actor_check CHECK ((actor = ANY (ARRAY['buyer'::text, 'seller'::text, 'staff'::text, 'system'::text])))
);


--
-- Name: TABLE dispute_events; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE dispute_events IS '00 A389 争议时间线事件（每个动作一条，同一事务写入；admin_only 的只给管理端）';


--
-- Name: dispute_events_id_seq; Type: SEQUENCE; Schema: -; Owner: -
--

CREATE SEQUENCE dispute_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: dispute_events_id_seq; Type: SEQUENCE OWNED BY; Schema: -; Owner: -
--

ALTER SEQUENCE dispute_events_id_seq OWNED BY dispute_events.id;


--
-- Name: dispute_items; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE dispute_items (
    id bigint NOT NULL,
    dispute_id bigint NOT NULL,
    usage_record_id bigint NOT NULL,
    entry_id bigint,
    amount bigint NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    refunded_amount bigint DEFAULT 0 NOT NULL,
    reversed_income bigint DEFAULT 0 NOT NULL,
    CONSTRAINT dispute_items_refunded_amount_check CHECK ((refunded_amount >= 0))
);


--
-- Name: COLUMN dispute_items.reversed_income; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN dispute_items.reversed_income IS 'A189 这笔争议的冲正冲掉的卖家收入合计（正数）；平台赔付卖家按它求和';


--
-- Name: disputes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE disputes (
    id bigint NOT NULL,
    dispute_no text NOT NULL,
    buyer_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    reason smallint NOT NULL,
    buyer_statement text,
    buyer_evidence_keys text[] DEFAULT '{}'::text[] NOT NULL,
    seller_reply text,
    seller_evidence_keys text[] DEFAULT '{}'::text[] NOT NULL,
    seller_reply_deadline timestamp with time zone,
    platform_evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    decision_basis text,
    refund_amount bigint,
    arbiter_id bigint,
    decided_at timestamp with time zone,
    buyer_appeal jsonb,
    seller_appeal jsonb,
    appeal_decision text,
    appeal_arbiter_id bigint,
    appeal_decided_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    evidence_refs text[] DEFAULT '{}'::text[] NOT NULL,
    escalated_at timestamp with time zone,
    buyer_withdrawn_at timestamp with time zone,
    buyer_supplements jsonb DEFAULT '[]'::jsonb NOT NULL,
    seller_replied_at timestamp with time zone,
    auto_triage jsonb,
    auto_rule text,
    seller_offer jsonb,
    resubmit_of bigint,
    seller_comp_amount bigint,
    seller_comp_entry_id bigint,
    seller_comp_at timestamp with time zone,
    CONSTRAINT disputes_check CHECK ((buyer_id <> seller_id)),
    CONSTRAINT disputes_check1 CHECK (((status <> ALL (ARRAY[4, 5, 6])) OR (decision_basis IS NOT NULL))),
    CONSTRAINT disputes_reason_check CHECK (((reason >= 1) AND (reason <= 4))),
    CONSTRAINT disputes_status_check CHECK (((status >= 1) AND (status <= 7)))
);


--
-- Name: COLUMN disputes.buyer_supplements; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.buyer_supplements IS '买家补充材料记录：[{at, note, evidence_keys}]，只追加';


--
-- Name: COLUMN disputes.seller_replied_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.seller_replied_at IS 'A154 卖家回应争议的时间（Reply 写入）；为空 = 没回应或迁移前回应的';


--
-- Name: COLUMN disputes.auto_triage; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.auto_triage IS 'D55 Z21 / T-O12 系统初筛判断：逐项异常、建议动作与金额、预勾证据、规则版本';


--
-- Name: COLUMN disputes.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.auto_rule IS 'D55 Z21 系统自动结案（自动退款 / 自动驳回）的规则名；为空 = 人工裁决或卖家同意';


--
-- Name: COLUMN disputes.seller_offer; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.seller_offer IS 'D55 Z22 卖家同意退款：{kind: full|partial, amount, at, buyer_deadline, buyer_response: accept|contest|deemed, responded_at, manual_reason}';


--
-- Name: COLUMN disputes.resubmit_of; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.resubmit_of IS 'D55 Z21 被系统自动驳回后买家补证据重提的原争议（每笔只能重提一次）';


--
-- Name: COLUMN disputes.seller_comp_amount; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN disputes.seller_comp_amount IS 'D55 Z21 自动退款被复核认定不该退时平台赔付卖家的金额（微元，结算明细 type = compensation）';


--
-- Name: egress_denied_logs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE egress_denied_logs (
    id bigint NOT NULL,
    host text NOT NULL,
    port integer,
    ip inet,
    reason text NOT NULL,
    asset_id bigint,
    listing_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    route_slot smallint,
    route_rev bigint,
    CONSTRAINT egress_denied_logs_route_slot_check CHECK ((route_slot = ANY (ARRAY[1, 2])))
);


--
-- Name: egress_retired_routes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE egress_retired_routes (
    asset_id bigint NOT NULL,
    rev bigint NOT NULL,
    base_url text NOT NULL,
    base_host text NOT NULL,
    base_port integer NOT NULL,
    sealed bytea NOT NULL,
    retired_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL
);


--
-- Name: TABLE egress_retired_routes; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE egress_retired_routes IS 'D17：正式反代路由切换后的过渡期路由（旧 f 版本），过期后由 ApplyPendingChange 顺手清理';


--
-- Name: email_deliveries; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE email_deliveries (
    id bigint NOT NULL,
    message_id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    to_masked text DEFAULT ''::text NOT NULL,
    subject text NOT NULL,
    provider text NOT NULL,
    status smallint NOT NULL,
    skip_reason text,
    provider_ref text,
    error text,
    attempts integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    sent_at timestamp with time zone,
    CONSTRAINT email_deliveries_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: email_dev_inbox; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE email_dev_inbox (
    id bigint NOT NULL,
    message_id bigint NOT NULL,
    to_addr text NOT NULL,
    subject text NOT NULL,
    body text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: engine_sync_tasks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE engine_sync_tasks (
    id bigint NOT NULL,
    kind text NOT NULL,
    object_id text NOT NULL,
    object_version bigint NOT NULL,
    depends_on bigint,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    status smallint DEFAULT 0 NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_run_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    locked_by text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: engine_user_keys; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE engine_user_keys (
    user_id bigint NOT NULL,
    key_cipher bytea NOT NULL,
    dek_wrapped bytea NOT NULL,
    kek_version text NOT NULL,
    key_tail text NOT NULL,
    engine_key_hash text NOT NULL,
    state smallint DEFAULT 1 NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    registered_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT engine_user_keys_state_check CHECK ((state = ANY (ARRAY[1, 2])))
);


--
-- Name: fee_rebates; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE fee_rebates (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    period date NOT NULL,
    base_amount bigint NOT NULL,
    rebate_amount bigint NOT NULL,
    rule_note text,
    entry_id bigint,
    status smallint DEFAULT 1 NOT NULL,
    created_by bigint,
    reviewed_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    detail jsonb DEFAULT '{}'::jsonb NOT NULL,
    review_note text,
    decided_at timestamp with time zone,
    CONSTRAINT fee_rebates_rebate_amount_check CHECK ((rebate_amount >= 0)),
    CONSTRAINT fee_rebates_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: files; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE files (
    id bigint NOT NULL,
    key text NOT NULL,
    purpose smallint NOT NULL,
    owner_type smallint NOT NULL,
    owner_id bigint NOT NULL,
    mime text NOT NULL,
    size bigint NOT NULL,
    sha256 text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    CONSTRAINT files_name_check CHECK ((char_length(name) <= 200)),
    CONSTRAINT files_size_check CHECK ((size >= 0))
);


--
-- Name: gateway_blocklist; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE gateway_blocklist (
    id bigint NOT NULL,
    scope smallint NOT NULL,
    scope_id bigint NOT NULL,
    reason text NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    lifted_at timestamp with time zone,
    CONSTRAINT gateway_blocklist_scope_check CHECK ((scope = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: gateway_rejections; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE gateway_rejections (
    id bigint NOT NULL,
    request_id text NOT NULL,
    user_id bigint NOT NULL,
    api_key_id bigint NOT NULL,
    call_type smallint NOT NULL,
    status_code smallint NOT NULL,
    error_code text NOT NULL,
    message text NOT NULL,
    client_ip inet,
    repeat_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone NOT NULL
);


--
-- Name: TABLE gateway_rejections; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE gateway_rejections IS 'D58 T-B5 网关鉴权阶段被拒、已认出 Key 的请求（拒绝日志，含 IP、请求 ID；00 D71（8）起保留 190 天）；鉴权之后的拒绝在 usage_records（未计费·拦截）';


--
-- Name: COLUMN gateway_rejections.message; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN gateway_rejections.message IS '网关固定中文文案（不含上游或引擎文字）';


--
-- Name: COLUMN gateway_rejections.repeat_count; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN gateway_rejections.repeat_count IS '同一把 Key、同一错误码在同一分钟里逐条写满 3 条后，又被拒的次数累加在这一条上';


--
-- Name: identity_signals; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE identity_signals (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    value_hash text NOT NULL,
    first_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    value_hint text
);


--
-- Name: COLUMN identity_signals.kind; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN identity_signals.kind IS '1 设备 2 登录 IP 3 支付账户 4 上游主机名 5 调用 IP 6 IP 网段 7 UA 摘要 8 手机号';


--
-- Name: identity_verification_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE identity_verification_events (
    id bigint NOT NULL,
    verification_id bigint NOT NULL,
    action text NOT NULL,
    from_status smallint,
    to_status smallint NOT NULL,
    actor_type smallint NOT NULL,
    actor_id bigint,
    opinion text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT identity_verification_events_action_check CHECK ((action = ANY (ARRAY['submit'::text, 'supplement'::text, 'approve'::text, 'reject'::text, 'request_info'::text, 'expire'::text, 'provider_result'::text])))
);


--
-- Name: identity_verifications; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE identity_verifications (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    real_name text NOT NULL,
    id_no_enc bytea NOT NULL,
    id_no_tail text NOT NULL,
    id_no_hash text NOT NULL,
    legal_person_hash text,
    materials jsonb DEFAULT '[]'::jsonb NOT NULL,
    provider text,
    provider_ref text,
    provider_result smallint DEFAULT 0 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    reviewer_id bigint,
    opinion text,
    submitted_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    valid_until date,
    legal_person_name text,
    operator_name text,
    operator_phone text,
    operator_email text,
    manual_reason text,
    expire_reason text,
    supplement_note text,
    supplemented_at timestamp with time zone,
    auto_approved boolean DEFAULT false NOT NULL,
    idem_key text,
    idem_hash text,
    org_code text,
    provider_detail jsonb,
    CONSTRAINT identity_verifications_expired_reason_ck CHECK (((status <> 5) OR (expire_reason IS NOT NULL))),
    CONSTRAINT identity_verifications_kind_check CHECK ((kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT identity_verifications_status_check CHECK (((status >= 1) AND (status <= 5)))
);


--
-- Name: COLUMN identity_verifications.org_code; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN identity_verifications.org_code IS 'T-B16 企业实名的统一社会信用代码明文（公开登记信息，开票信息带出税号用）；个人为空';


--
-- Name: COLUMN identity_verifications.provider_detail; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN identity_verifications.provider_detail IS 'D60 Z06/Z07 自动核验详情：{called, unavailable, outcome, checks[], operator{}, related_hits, route, reason, rule, version, at}';


--
-- Name: income_auto_transfer_rules; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE income_auto_transfer_rules (
    user_id bigint NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    threshold bigint NOT NULL,
    amount bigint NOT NULL,
    daily_max bigint NOT NULL,
    last_version bigint,
    last_run_at timestamp with time zone,
    last_result smallint,
    last_message text,
    last_transfer_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT income_auto_transfer_rules_amount_check CHECK (((amount > 0) AND ((amount % (10000)::bigint) = 0))),
    CONSTRAINT income_auto_transfer_rules_check CHECK (((daily_max >= amount) AND ((daily_max % (10000)::bigint) = 0))),
    CONSTRAINT income_auto_transfer_rules_last_result_check CHECK ((last_result = ANY (ARRAY[1, 2, 3, 4]))),
    CONSTRAINT income_auto_transfer_rules_threshold_check CHECK (((threshold > 0) AND ((threshold % (10000)::bigint) = 0)))
);


--
-- Name: income_transfers; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE income_transfers (
    id bigint NOT NULL,
    transfer_no text NOT NULL,
    user_id bigint NOT NULL,
    mode smallint NOT NULL,
    statement_id bigint,
    amount bigint NOT NULL,
    status smallint NOT NULL,
    idempotency_key text NOT NULL,
    seller_ledger_id bigint,
    wallet_transaction_id bigint,
    reviewer_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    absorbed_statement_id bigint,
    available_before bigint,
    balance_after bigint,
    review_reason text,
    reject_reason text,
    auto boolean DEFAULT false NOT NULL,
    CONSTRAINT income_transfers_amount_check CHECK ((amount > 0)),
    CONSTRAINT income_transfers_check CHECK (((mode = 2) = (statement_id IS NOT NULL))),
    CONSTRAINT income_transfers_mode_check CHECK ((mode = ANY (ARRAY[1, 2]))),
    CONSTRAINT income_transfers_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: init_import_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE init_import_requests (
    id bigint NOT NULL,
    source_name text NOT NULL,
    digest text NOT NULL,
    payload jsonb NOT NULL,
    summary jsonb NOT NULL,
    note text,
    status smallint DEFAULT 1 NOT NULL,
    requested_by bigint NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_opinion text,
    result jsonb,
    CONSTRAINT init_import_requests_check1 CHECK (((status = 1) = (reviewed_by IS NULL))),
    CONSTRAINT init_import_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: invoice_checks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE invoice_checks (
    id bigint NOT NULL,
    target smallint NOT NULL,
    target_id bigint NOT NULL,
    statement_id bigint NOT NULL,
    provider text NOT NULL,
    outcome smallint NOT NULL,
    reasons jsonb NOT NULL,
    query jsonb NOT NULL,
    result jsonb NOT NULL,
    actor_id bigint,
    created_at timestamp with time zone NOT NULL,
    CONSTRAINT invoice_checks_target_check CHECK ((target = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE invoice_checks; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE invoice_checks IS 'D49 发票查验记录（供应商上传后自动查、财务登记前查、重新查验）';


--
-- Name: COLUMN invoice_checks.outcome; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN invoice_checks.outcome IS '1 查验一致 2 查验不符 3 作废 4 红冲 5 查无此票 6 服务不可用 7 需人工核对（缺开票方或购买方的比对依据，A128）';


--
-- Name: invoice_profiles; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE invoice_profiles (
    user_id bigint NOT NULL,
    title text NOT NULL,
    tax_no text,
    address text,
    phone text,
    bank_name text,
    bank_account text,
    email text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: key_budget_scans; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE key_budget_scans (
    api_key_id bigint NOT NULL,
    scanned_used bigint NOT NULL,
    key_version bigint NOT NULL,
    period_start timestamp with time zone,
    scanned_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: kyc_audits; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE kyc_audits (
    verification_id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    reason smallint NOT NULL,
    approved_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    due_at timestamp with time zone NOT NULL,
    result smallint,
    handled_by bigint,
    handled_at timestamp with time zone,
    note text,
    CONSTRAINT kyc_audits_kind_check CHECK ((kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT kyc_audits_reason_check CHECK ((reason = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE kyc_audits; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE kyc_audits IS 'D60 Z06/Z07 实名事后抽查；00 D84 取消，只留历史';


--
-- Name: COLUMN kyc_audits.result; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN kyc_audits.result IS '1 无问题 2 有问题、已撤销实名 3 有问题、记录早已失效且无依赖它生效的实名，无可撤销 4 抽查已取消（00 D84，未检查）';


--
-- Name: listing_audits; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_audits (
    review_id bigint NOT NULL,
    listing_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    reason smallint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    due_at timestamp with time zone NOT NULL,
    result smallint,
    handled_by bigint,
    handled_at timestamp with time zone,
    note text,
    auto_extends smallint DEFAULT 0 NOT NULL,
    CONSTRAINT listing_audits_reason_check CHECK ((reason = ANY (ARRAY[1, 2]))),
    CONSTRAINT listing_audits_result_check CHECK ((result = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE listing_audits; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_audits IS 'D55 Z01 / T-O13 免审上架的事后抽查';


--
-- Name: COLUMN listing_audits.handled_by; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_audits.handled_by IS '处理人；系统按抽检结果自动出结论时为空（D84）';


--
-- Name: COLUMN listing_audits.auto_extends; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_audits.auto_extends IS 'D84 系统自动出结论时因样本不足或有异常顺延的次数（最多 3 次，之后按现有结果出结论）';


--
-- Name: listing_auto_retests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_auto_retests (
    listing_id bigint NOT NULL,
    paused_at timestamp with time zone NOT NULL,
    pause_reason text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_at timestamp with time zone,
    last_report_id bigint,
    last_at timestamp with time zone,
    budget_stop_day date,
    reminded_days integer[] DEFAULT '{}'::integer[] NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    human_reason text
);


--
-- Name: TABLE listing_auto_retests; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_auto_retests IS 'D55 Z02 系统暂停后的自动重测进度（不占卖家每天 3 次额度，计入 probe_daily_budget）';


--
-- Name: COLUMN listing_auto_retests.human_reason; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_auto_retests.human_reason IS 'D84 指纹、附加量暂停不再自动重测、转人工复核的原因（为空 = 系统自动重测中）';


--
-- Name: listing_metrics; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_metrics (
    listing_id bigint NOT NULL,
    time_window smallint NOT NULL,
    success_rate_ppm integer,
    ttft_p50_ms integer,
    rate_429_ppm integer,
    estimated_usage_ratio_ppm integer,
    meter_dev_ratio_ppm integer,
    volume_tokens bigint DEFAULT 0 NOT NULL,
    sample_n integer DEFAULT 0 NOT NULL,
    route_score integer,
    weight integer,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    out_tps_milli integer,
    tput_n integer DEFAULT 0 NOT NULL,
    CONSTRAINT listing_metrics_time_window_check CHECK (((time_window >= 1) AND (time_window <= 5)))
);


--
-- Name: COLUMN listing_metrics.out_tps_milli; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_metrics.out_tps_milli IS '输出吞吐（token/s × 1000）= Σ tput_out_tokens × 1000 × 1000 ÷ Σ tput_gen_ms；没有样本为 NULL';


--
-- Name: COLUMN listing_metrics.tput_n; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_metrics.tput_n IS '吞吐样本数（对外展示按 market_min_samples 门槛）';


--
-- Name: listing_metrics_history; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_metrics_history (
    listing_id bigint NOT NULL,
    time_window smallint NOT NULL,
    day date NOT NULL,
    success_rate_ppm integer,
    ttft_p50_ms integer,
    rate_429_ppm integer,
    estimated_usage_ratio_ppm integer,
    meter_dev_ratio_ppm integer,
    volume_tokens bigint DEFAULT 0 NOT NULL,
    sample_n integer DEFAULT 0 NOT NULL,
    route_score integer,
    weight integer,
    computed_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: listing_overhead_stats; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_overhead_stats (
    listing_id bigint NOT NULL,
    window_days integer NOT NULL,
    live_n integer DEFAULT 0 NOT NULL,
    live_min bigint,
    live_median bigint,
    live_max bigint,
    live_cache_ppm integer,
    traffic_n integer DEFAULT 0 NOT NULL,
    traffic_adj_median bigint,
    traffic_adj_p90 bigint,
    traffic_adj_max bigint,
    traffic_cache_n integer DEFAULT 0 NOT NULL,
    traffic_cache_ppm integer,
    above_max_n integer DEFAULT 0 NOT NULL,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    traffic_raw_n integer DEFAULT 0 NOT NULL,
    traffic_raw_median bigint,
    traffic_raw_p90 bigint,
    traffic_raw_max bigint,
    traffic_above_max_n integer DEFAULT 0 NOT NULL,
    buyer_check smallint,
    buyer_check_at timestamp with time zone
);


--
-- Name: TABLE listing_overhead_stats; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_overhead_stats IS '附加量分布与缓存命中的滚动监控（00 A53、A54）：探活观测、买家实际流量 adj 与缓存命中；每小时由 verification.overhead_stats 重算';


--
-- Name: COLUMN listing_overhead_stats.traffic_raw_n; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_overhead_stats.traffic_raw_n IS '窗口内买家流量里可算不封顶附加量观测的笔数（输入侧已校准、计数完整、有上游输入）';


--
-- Name: COLUMN listing_overhead_stats.traffic_raw_median; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_overhead_stats.traffic_raw_median IS '买家流量不封顶观测（上游输入总量 − 平台计数）的中位数；buyer 承担挂牌整体核对用它（00 D25（2））';


--
-- Name: COLUMN listing_overhead_stats.traffic_above_max_n; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_overhead_stats.traffic_above_max_n IS '买家流量不封顶观测超过生效上限 max 的笔数（监控；traffic_adj_* 被上限封顶看不到这部分）';


--
-- Name: COLUMN listing_overhead_stats.buyer_check; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_overhead_stats.buyer_check IS 'buyer 承担挂牌整体核对（00 D25（2））：NULL 未核对（样本不足或非 buyer 挂牌）；1 正常；2 偏高（已记风控事件并提前抽检）';


--
-- Name: listing_pause_notes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_pause_notes (
    listing_id bigint NOT NULL,
    paused_at timestamp with time zone NOT NULL,
    note text NOT NULL,
    file_keys text[] DEFAULT '{}'::text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE listing_pause_notes; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_pause_notes IS 'D55 Z03 卖家对需复核暂停的补充说明';


--
-- Name: listing_price_rules; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_price_rules (
    listing_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    mode smallint NOT NULL,
    ratio_ppm integer NOT NULL,
    floor_in bigint NOT NULL,
    floor_out bigint NOT NULL,
    enabled boolean NOT NULL,
    last_run_day date,
    last_run_at timestamp with time zone,
    last_outcome smallint,
    last_note text,
    suggest_in bigint,
    suggest_out bigint,
    suggest_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    CONSTRAINT listing_price_rules_floor_in_check CHECK ((floor_in > 0)),
    CONSTRAINT listing_price_rules_floor_out_check CHECK ((floor_out > 0)),
    CONSTRAINT listing_price_rules_last_outcome_check CHECK (((last_outcome >= 1) AND (last_outcome <= 8))),
    CONSTRAINT listing_price_rules_mode_check CHECK ((mode = ANY (ARRAY[1, 2]))),
    CONSTRAINT listing_price_rules_ratio_ppm_check CHECK (((ratio_ppm >= 0) AND (ratio_ppm <= 2000000)))
);


--
-- Name: TABLE listing_price_rules; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_price_rules IS 'D61 Z04 卖家自动调价规则：按指导价比例或市场最低价减 x%，必设底价；系统每天最多代调一次，照 6.3 规则提交';


--
-- Name: listing_prices; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_prices (
    id bigint NOT NULL,
    listing_id bigint NOT NULL,
    price_in bigint NOT NULL,
    price_out bigint NOT NULL,
    price_cache_read bigint NOT NULL,
    price_cache_write bigint NOT NULL,
    cache_supported boolean DEFAULT true NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    effective_to timestamp with time zone,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    canceled_at timestamp with time zone,
    change_kind smallint DEFAULT 0 NOT NULL,
    CONSTRAINT listing_prices_change_kind_check CHECK (((change_kind >= 0) AND (change_kind <= 2))),
    CONSTRAINT listing_prices_check CHECK (((effective_to IS NULL) OR (effective_to > effective_from))),
    CONSTRAINT listing_prices_price_cache_read_check CHECK (((price_cache_read >= 0) AND ((price_cache_read % (100)::bigint) = 0))),
    CONSTRAINT listing_prices_price_cache_write_check CHECK (((price_cache_write >= 0) AND ((price_cache_write % (100)::bigint) = 0))),
    CONSTRAINT listing_prices_price_in_check CHECK (((price_in >= 0) AND ((price_in % (100)::bigint) = 0))),
    CONSTRAINT listing_prices_price_out_check CHECK (((price_out >= 0) AND ((price_out % (100)::bigint) = 0)))
);


--
-- Name: listing_reviews; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_reviews (
    id bigint NOT NULL,
    listing_id bigint NOT NULL,
    asset_version_id bigint,
    type smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    verification_report_id bigint,
    applicant_id bigint,
    reviewer_id bigint,
    opinion text,
    risk_tags text[] DEFAULT '{}'::text[] NOT NULL,
    submitted_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    seller_statements jsonb DEFAULT '[]'::jsonb NOT NULL,
    reused_report boolean DEFAULT false NOT NULL,
    auto_route jsonb
);


--
-- Name: COLUMN listing_reviews.auto_route; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_reviews.auto_route IS 'D55 Z01 免审判断：{approved, reasons[], at}；免审开关关闭时为空';


--
-- Name: listing_route_daily; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_route_daily (
    listing_id bigint NOT NULL,
    day date NOT NULL,
    candidate_n bigint DEFAULT 0 NOT NULL,
    selected_n bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: listing_stats_5m; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_stats_5m (
    listing_id bigint NOT NULL,
    bucket_start timestamp with time zone NOT NULL,
    req_n integer DEFAULT 0 NOT NULL,
    success_n integer DEFAULT 0 NOT NULL,
    err_429_n integer DEFAULT 0 NOT NULL,
    ttft_p50_ms integer,
    ttft_p95_ms integer,
    in_tokens bigint DEFAULT 0 NOT NULL,
    out_tokens bigint DEFAULT 0 NOT NULL,
    gross_amount bigint DEFAULT 0 NOT NULL,
    estimated_n integer DEFAULT 0 NOT NULL,
    meter_dev_n integer DEFAULT 0 NOT NULL,
    reversed_related_n integer DEFAULT 0 NOT NULL,
    reversed_related_tokens bigint DEFAULT 0 NOT NULL,
    tput_out_tokens bigint DEFAULT 0 NOT NULL,
    tput_gen_ms bigint DEFAULT 0 NOT NULL,
    tput_n integer DEFAULT 0 NOT NULL,
    tput_burst_n integer DEFAULT 0 NOT NULL,
    CONSTRAINT listing_stats_5m_reversed_related_tokens_check CHECK ((reversed_related_tokens >= 0))
)
PARTITION BY RANGE (bucket_start);


--
-- Name: COLUMN listing_stats_5m.tput_out_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_stats_5m.tput_out_tokens IS '吞吐样本的可见输出 token 合计（流式、成功、未中途断开、可见输出 ≥ 20 token；不含不可见的推理 token）';


--
-- Name: COLUMN listing_stats_5m.tput_gen_ms; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_stats_5m.tput_gen_ms IS '吞吐样本的生成耗时合计（毫秒）= Σ（结束 − 首个内容分片）';


--
-- Name: COLUMN listing_stats_5m.tput_n; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_stats_5m.tput_n IS '吞吐样本数';


--
-- Name: COLUMN listing_stats_5m.tput_burst_n; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listing_stats_5m.tput_burst_n IS '被当作伪流式丢弃的吞吐样本数（可见输出够、首字后发完的速度超过 5000 token/s，多半是上游整段生成完再一次性吐出）';


--
-- Name: listing_trust_baselines; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listing_trust_baselines (
    listing_id bigint NOT NULL,
    report_id bigint NOT NULL,
    source_reports bigint[] DEFAULT '{}'::bigint[] NOT NULL,
    metrics jsonb DEFAULT '{}'::jsonb NOT NULL,
    established_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT listing_trust_baselines_metrics_check CHECK ((jsonb_typeof(metrics) = 'object'::text))
);


--
-- Name: TABLE listing_trust_baselines; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE listing_trust_baselines IS '可信报告基线（D38）：上架、变更验真通过的报告测到的数字，按完成时间依次合并';


--
-- Name: listings; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE listings (
    id bigint NOT NULL,
    asset_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    model_code text NOT NULL,
    upstream_model text NOT NULL,
    protocol smallint NOT NULL,
    source_tag smallint NOT NULL,
    short_code text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    paused_by smallint,
    pause_reason text,
    verify_status smallint DEFAULT 0 NOT NULL,
    last_verified_at timestamp with time zone,
    last_report_id bigint,
    rpm_limit integer DEFAULT 60 NOT NULL,
    tpm_limit integer DEFAULT 200000 NOT NULL,
    current_price_id bigint,
    weight integer DEFAULT 1 NOT NULL,
    route_tier smallint DEFAULT 1 NOT NULL,
    engine_state smallint DEFAULT 0 NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    engine_synced_version bigint DEFAULT 0 NOT NULL,
    listed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    status_changed_at timestamp with time zone DEFAULT now() NOT NULL,
    paused_at timestamp with time zone,
    pause_note text,
    delisted_at timestamp with time zone,
    delist_violation boolean DEFAULT false NOT NULL,
    activation_requested_at timestamp with time zone,
    auto_approved boolean DEFAULT false NOT NULL,
    price_cap_exceeded_since timestamp with time zone,
    low_price_watch_until timestamp with time zone,
    weight_override integer,
    route_score_ppm integer,
    pending_upstream_model text,
    pending_rpm_limit integer,
    pending_tpm_limit integer,
    pending_version_id bigint,
    pause_statements jsonb DEFAULT '[]'::jsonb NOT NULL,
    overhead_bearer smallint DEFAULT 1 NOT NULL,
    overhead_bearer_pending smallint,
    overhead_bearer_effective_at timestamp with time zone,
    overhead_in_tokens bigint,
    overhead_baseline_tokens bigint,
    overhead_last_tokens bigint,
    overhead_measured_at timestamp with time zone,
    overhead_report_id bigint,
    overhead_min_tokens bigint,
    overhead_median_tokens bigint,
    overhead_last_min_tokens bigint,
    overhead_last_median_tokens bigint,
    overhead_cache_ppm integer,
    overhead_cache_verify_ppm integer,
    overhead_cache_source smallint,
    overhead_cache_updated_at timestamp with time zone,
    overhead_baseline_legacy boolean DEFAULT false NOT NULL,
    po_item_id bigint,
    data_policy jsonb,
    data_policy_pending jsonb,
    data_policy_effective_at timestamp with time zone,
    data_policy_updated_at timestamp with time zone,
    cap_tools smallint DEFAULT 0 NOT NULL,
    cap_vision smallint DEFAULT 0 NOT NULL,
    cap_json smallint DEFAULT 0 NOT NULL,
    declared_context_len integer,
    declared_max_output integer,
    declared_ttft_p50_ms integer,
    caps_verified_at timestamp with time zone,
    declared_tools boolean DEFAULT false NOT NULL,
    declared_vision boolean DEFAULT false NOT NULL,
    declared_json boolean DEFAULT false NOT NULL,
    follow_upstream_cost boolean DEFAULT true NOT NULL,
    cost_follow_pending jsonb,
    upstream_overhead_ppm integer,
    upstream_overhead_at timestamp with time zone,
    upstream_resume_ok_at timestamp with time zone,
    CONSTRAINT listings_cap_json_check CHECK (((cap_json >= 0) AND (cap_json <= 3))),
    CONSTRAINT listings_cap_tools_check CHECK (((cap_tools >= 0) AND (cap_tools <= 3))),
    CONSTRAINT listings_cap_vision_check CHECK (((cap_vision >= 0) AND (cap_vision <= 3))),
    CONSTRAINT listings_check CHECK (((status <> 6) OR (pause_reason IS NOT NULL))),
    CONSTRAINT listings_overhead_baseline_tokens_check CHECK ((overhead_baseline_tokens >= 0)),
    CONSTRAINT listings_overhead_bearer_check CHECK ((overhead_bearer = ANY (ARRAY[1, 2]))),
    CONSTRAINT listings_overhead_bearer_pending_check CHECK ((overhead_bearer_pending = ANY (ARRAY[1, 2]))),
    CONSTRAINT listings_overhead_cache_ppm_check CHECK (((overhead_cache_ppm >= 0) AND (overhead_cache_ppm <= 1000000))),
    CONSTRAINT listings_overhead_cache_source_check CHECK ((overhead_cache_source = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT listings_overhead_cache_verify_ppm_check CHECK (((overhead_cache_verify_ppm >= 0) AND (overhead_cache_verify_ppm <= 1000000))),
    CONSTRAINT listings_overhead_in_tokens_check CHECK ((overhead_in_tokens >= 0)),
    CONSTRAINT listings_overhead_last_median_tokens_check CHECK ((overhead_last_median_tokens >= 0)),
    CONSTRAINT listings_overhead_last_min_tokens_check CHECK ((overhead_last_min_tokens >= 0)),
    CONSTRAINT listings_overhead_last_tokens_check CHECK ((overhead_last_tokens >= 0)),
    CONSTRAINT listings_overhead_median_tokens_check CHECK ((overhead_median_tokens >= 0)),
    CONSTRAINT listings_overhead_min_tokens_check CHECK ((overhead_min_tokens >= 0)),
    CONSTRAINT listings_overhead_pending_chk CHECK (((overhead_bearer_pending IS NULL) = (overhead_bearer_effective_at IS NULL))),
    CONSTRAINT listings_pause_reason_check CHECK ((pause_reason = ANY (ARRAY['seller'::text, 'operator'::text, 'upstream_auth'::text, 'unavailable'::text, 'low_success'::text, 'metering'::text, 'fingerprint'::text, 'address'::text, 'reconcile'::text, 'idle'::text, 'seller_frozen'::text, 'account_disabled'::text, 'price_cap'::text, 'overhead'::text, 'po_exhausted'::text, 'po_exclusive'::text, 'po_supplier'::text, 'upstream_cost'::text]))),
    CONSTRAINT listings_pending_rpm_limit_check CHECK ((pending_rpm_limit > 0)),
    CONSTRAINT listings_pending_tpm_limit_check CHECK ((pending_tpm_limit > 0)),
    CONSTRAINT listings_protocol_check CHECK ((protocol = ANY (ARRAY[1, 2]))),
    CONSTRAINT listings_route_tier_check CHECK ((route_tier = ANY (ARRAY[1, 2]))),
    CONSTRAINT listings_rpm_limit_check CHECK ((rpm_limit > 0)),
    CONSTRAINT listings_short_code_check CHECK ((short_code ~ '^[a-z0-9]{6}$'::text)),
    CONSTRAINT listings_source_tag_check CHECK ((source_tag = ANY (ARRAY[1, 2]))),
    CONSTRAINT listings_status_check CHECK (((status >= 1) AND (status <= 7))),
    CONSTRAINT listings_tpm_limit_check CHECK ((tpm_limit > 0)),
    CONSTRAINT listings_weight_check CHECK ((weight >= 1)),
    CONSTRAINT listings_weight_override_check CHECK ((weight_override >= 1))
);


--
-- Name: COLUMN listings.overhead_bearer; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_bearer IS '附加提示词由谁承担（enum.Overhead*）：1 seller 纯净计费（计费时扣除实测附加量）2 buyer（附加量计入，挂牌公示）；已有挂牌回填 1';


--
-- Name: COLUMN listings.overhead_bearer_pending; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_bearer_pending IS '待生效承担方式（seller→buyer 公示期，到 overhead_bearer_effective_at 由 pricing.apply_scheduled 切换）';


--
-- Name: COLUMN listings.overhead_in_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_in_tokens IS '生效附加量上限（D18 起为 V17 分布的 max）：计费扣减上限、计量交叉校验、余额预检、可用上下文用它；NULL = 未实测，按 0';


--
-- Name: COLUMN listings.overhead_baseline_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_baseline_tokens IS '附加量复测基线（max 口径）：首次实测或运营认可时确认；「明显变大」= 最近实测 max 与它比';


--
-- Name: COLUMN listings.overhead_last_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_last_tokens IS '最近一次实测的 max（明显变大暂停时不进生效值）';


--
-- Name: COLUMN listings.overhead_report_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_report_id IS '最近一次实测所在的 verification_reports.id';


--
-- Name: COLUMN listings.overhead_min_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_min_tokens IS '生效附加量分布的最小值（D18）：展示区间下限；探活汇总可下调';


--
-- Name: COLUMN listings.overhead_median_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_median_tokens IS '生效附加量分布的中位数（D18）：比价 / 路由每次固定成本、「每次约 ¥x」用它；探活汇总持续更新，不超过 max';


--
-- Name: COLUMN listings.overhead_last_min_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_last_min_tokens IS '最近一次实测的 min（与 overhead_last_tokens 同时写，运营认可时搬进生效值）';


--
-- Name: COLUMN listings.overhead_last_median_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_last_median_tokens IS '最近一次实测的中位数';


--
-- Name: COLUMN listings.overhead_cache_ppm; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_cache_ppm IS '附加部分的缓存命中比例（D19，ppm）：生效值，「每次约 ¥x」与比价用；buyer 挂牌买家流量样本够时取流量中位数，否则取验真值；NULL = 未知按 0';


--
-- Name: COLUMN listings.overhead_cache_verify_ppm; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_cache_verify_ppm IS '最近一次验真（V17）测出的附加部分缓存命中比例（ppm）';


--
-- Name: COLUMN listings.overhead_cache_source; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_cache_source IS 'overhead_cache_ppm 的来源：1 验真（V17 第一个样本，冷缓存保守估计）2 买家实际流量中位数 3 探活样本中位数（流量不足时）';


--
-- Name: COLUMN listings.overhead_baseline_legacy; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.overhead_baseline_legacy IS '附加量基线是 D18 之前的旧口径（最短请求中位数）：下一次按新口径实测时只重新定基、不判明显变大（00 D25（1））';


--
-- Name: COLUMN listings.po_item_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.po_item_id IS '非空 = 平台采购挂牌（主体是平台内部卖家，asset_id 指向供应商资产，D33）';


--
-- Name: COLUMN listings.data_policy; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.data_policy IS '数据政策（卖家自报，D37）：{retention, retention_days, training, region, policy_url, note}；NULL = 未声明。平台采购挂牌为 NULL 时取采购单 data_terms';


--
-- Name: COLUMN listings.data_policy_pending; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.data_policy_pending IS '公示中的数据政策（对买家更不利的变更，到 data_policy_effective_at 生效；读时到点即视为生效）。空对象 {} = 撤回全部声明';


--
-- Name: COLUMN listings.cap_tools; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.cap_tools IS '工具调用能力：0 未声明 1 声明待核实 2 核实支持 3 核实不支持（00 A391）';


--
-- Name: COLUMN listings.cap_vision; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.cap_vision IS '图片输入能力：取值同 cap_tools（00 A391）';


--
-- Name: COLUMN listings.cap_json; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.cap_json IS 'JSON 模式（response_format）能力：取值同 cap_tools（00 A391）';


--
-- Name: COLUMN listings.declared_tools; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.declared_tools IS '卖家声明支持工具调用（00 A391）；核实结果在 cap_tools';


--
-- Name: COLUMN listings.declared_vision; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.declared_vision IS '卖家声明支持图片输入（00 A391）；核实结果在 cap_vision';


--
-- Name: COLUMN listings.declared_json; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN listings.declared_json IS '卖家声明支持 JSON 模式（00 A391）；核实结果在 cap_json';


--
-- Name: market_model_stats; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE market_model_stats (
    model_code text NOT NULL,
    min_price_in bigint,
    min_price_out bigint,
    min_price_listing_id bigint,
    listing_count integer DEFAULT 0 NOT NULL,
    official_count integer DEFAULT 0 NOT NULL,
    success_rate_24h_ppm integer,
    ttft_p50_24h_ms integer,
    volume_24h_tokens bigint DEFAULT 0 NOT NULL,
    sample_n_24h integer DEFAULT 0 NOT NULL,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    out_tps_24h_milli integer,
    tput_n_24h integer DEFAULT 0 NOT NULL
);


--
-- Name: market_price_daily; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE market_price_daily (
    model_code text NOT NULL,
    day date NOT NULL,
    min_composite bigint NOT NULL,
    min_price_in bigint NOT NULL,
    min_price_out bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE market_price_daily; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE market_price_daily IS '00 A390 模型每日最低价（北京时间自然日，取当天最低）';


--
-- Name: market_price_hourly; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE market_price_hourly (
    model_code text NOT NULL,
    hour timestamp with time zone NOT NULL,
    min_composite bigint NOT NULL,
    min_price_in bigint NOT NULL,
    min_price_out bigint NOT NULL,
    ref_composite bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE market_price_hourly; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE market_price_hourly IS '00 A417 模型每小时最低价（北京时间整点，取这一小时最低），保留 90 天';


--
-- Name: messages; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE messages (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    title text NOT NULL,
    body text NOT NULL,
    read_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    target text,
    dedupe_key text
);


--
-- Name: models_catalog; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE models_catalog (
    model_code text NOT NULL,
    aliases text[] DEFAULT '{}'::text[] NOT NULL,
    display_name text NOT NULL,
    vendor text NOT NULL,
    origin smallint NOT NULL,
    filing_no text,
    ref_price_in bigint NOT NULL,
    ref_price_out bigint NOT NULL,
    ref_price_cache_read bigint NOT NULL,
    ref_price_cache_write bigint NOT NULL,
    ref_currency text DEFAULT 'CNY'::text NOT NULL,
    ref_fx_rate numeric(12,6),
    ref_source text,
    ref_date date,
    guide_price_in bigint,
    guide_price_out bigint,
    cap_ratio_ppm integer DEFAULT 1000000 NOT NULL,
    floor_ratio_ppm integer DEFAULT 200000 NOT NULL,
    context_length integer,
    max_output_tokens integer,
    capabilities jsonb DEFAULT '{}'::jsonb NOT NULL,
    count_method smallint NOT NULL,
    tokenizer text,
    meter_rebill boolean DEFAULT false NOT NULL,
    low_balance_threshold bigint DEFAULT 0 NOT NULL,
    baseline_version text,
    status smallint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    kind smallint DEFAULT 1 NOT NULL,
    featured boolean DEFAULT false NOT NULL,
    cost_basis_usd_in bigint,
    cost_basis_usd_out bigint,
    cost_basis_usd_cache_read bigint,
    cost_basis_usd_cache_write bigint,
    cost_basis_source text,
    cost_basis_date date,
    ref_note text,
    CONSTRAINT models_catalog_cap_ratio_ppm_check CHECK ((cap_ratio_ppm > 0)),
    CONSTRAINT models_catalog_check CHECK ((cap_ratio_ppm >= floor_ratio_ppm)),
    CONSTRAINT models_catalog_cost_basis_usd_cache_read_check CHECK (((cost_basis_usd_cache_read IS NULL) OR (cost_basis_usd_cache_read >= 0))),
    CONSTRAINT models_catalog_cost_basis_usd_cache_write_check CHECK (((cost_basis_usd_cache_write IS NULL) OR (cost_basis_usd_cache_write >= 0))),
    CONSTRAINT models_catalog_cost_basis_usd_in_check CHECK (((cost_basis_usd_in IS NULL) OR (cost_basis_usd_in >= 0))),
    CONSTRAINT models_catalog_cost_basis_usd_out_check CHECK (((cost_basis_usd_out IS NULL) OR (cost_basis_usd_out >= 0))),
    CONSTRAINT models_catalog_count_method_check CHECK ((count_method = ANY (ARRAY[1, 2]))),
    CONSTRAINT models_catalog_floor_ratio_ppm_check CHECK ((floor_ratio_ppm >= 0)),
    CONSTRAINT models_catalog_kind_check CHECK ((kind = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT models_catalog_model_code_check CHECK ((model_code ~ '^[a-z0-9][a-z0-9._-]*$'::text)),
    CONSTRAINT models_catalog_origin_check CHECK ((origin = ANY (ARRAY[1, 2]))),
    CONSTRAINT models_catalog_ref_price_cache_read_check CHECK ((ref_price_cache_read >= 0)),
    CONSTRAINT models_catalog_ref_price_cache_write_check CHECK ((ref_price_cache_write >= 0)),
    CONSTRAINT models_catalog_ref_price_in_check CHECK ((ref_price_in >= 0)),
    CONSTRAINT models_catalog_ref_price_out_check CHECK ((ref_price_out >= 0))
);


--
-- Name: COLUMN models_catalog.ref_source; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN models_catalog.ref_source IS '参考价对外来源（短标签，最长 40 字，不含网址与待办字样；公开接口下发）';


--
-- Name: COLUMN models_catalog.kind; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN models_catalog.kind IS '模型类型：1 chat 对话 2 embedding 向量 3 rerank 重排（00 A390）；有未下架挂牌时不可改';


--
-- Name: COLUMN models_catalog.featured; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN models_catalog.featured IS '00 A417 实时价格页精选（运营在模型目录勾选）';


--
-- Name: COLUMN models_catalog.ref_note; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN models_catalog.ref_note IS '参考价内部备注（取价页地址、取价方式、待核对事项；仅管理端可见，评审 B1）';


--
-- Name: notify_settings; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE notify_settings (
    user_id bigint NOT NULL,
    settings jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: official_endpoints; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE official_endpoints (
    id bigint NOT NULL,
    vendor text NOT NULL,
    host text NOT NULL,
    protocol smallint NOT NULL,
    api_base text NOT NULL,
    provider_prefix text NOT NULL,
    model_codes text[] DEFAULT '{}'::text[] NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    created_by bigint,
    reviewed_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    pending_action text,
    pending_payload jsonb,
    requested_by bigint,
    requested_at timestamp with time zone,
    last_requested_by bigint,
    reviewed_at timestamp with time zone,
    review_note text,
    CONSTRAINT official_endpoints_api_base_check CHECK ((api_base ~~ 'https://%'::text)),
    CONSTRAINT official_endpoints_create_pending_chk CHECK (((status <> 1) OR (pending_action = 'create'::text))),
    CONSTRAINT official_endpoints_host_check CHECK (((host = lower(host)) AND (host !~ '[/:*]'::text))),
    CONSTRAINT official_endpoints_pending_action_check CHECK ((pending_action = ANY (ARRAY['create'::text, 'update'::text]))),
    CONSTRAINT official_endpoints_pending_chk CHECK ((((pending_action IS NULL) = (requested_by IS NULL)) AND ((pending_action IS NULL) = (requested_at IS NULL)) AND ((pending_action IS NULL) = (pending_payload IS NULL)))),
    CONSTRAINT official_endpoints_protocol_check CHECK ((protocol = ANY (ARRAY[1, 2])))
);


--
-- Name: payout_accounts; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE payout_accounts (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    holder_name text NOT NULL,
    account_no_enc bytea NOT NULL,
    account_no_tail text NOT NULL,
    account_no_hash text NOT NULL,
    bank_name text NOT NULL,
    account_kind smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    verified_at timestamp with time zone,
    is_default boolean DEFAULT false NOT NULL,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    verified_by bigint,
    verify_method text,
    verify_note text,
    channel_outcome smallint,
    channel_note text,
    channel_checked_at timestamp with time zone,
    CONSTRAINT payout_accounts_account_kind_check CHECK ((account_kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT payout_accounts_status_check CHECK (((status >= 1) AND (status <= 4)))
);


--
-- Name: COLUMN payout_accounts.channel_outcome; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN payout_accounts.channel_outcome IS 'D56 Z08 账户核验渠道结论：1 一致 2 不一致 3 退票 / 打款失败 4 服务不可用；为空 = 没核验';


--
-- Name: platform_accounts; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE platform_accounts (
    code text NOT NULL,
    name text NOT NULL,
    balance bigint DEFAULT 0 NOT NULL,
    posted_through bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: platform_ledgers; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE platform_ledgers (
    id bigint NOT NULL,
    account_code text NOT NULL,
    amount bigint NOT NULL,
    ref_type smallint NOT NULL,
    ref_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: playground_keys; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE playground_keys (
    user_id bigint NOT NULL,
    api_key_id bigint NOT NULL,
    salt bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT playground_keys_salt_check CHECK ((length(salt) = 32))
);


--
-- Name: TABLE playground_keys; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE playground_keys IS '00 A391 买家的 Playground 专用 Key 与派生明文用的随机盐（明文 = sk-st- + HMAC(pepper, salt)，不入库）';


--
-- Name: po_availability_checks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_availability_checks (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    period_from timestamp with time zone NOT NULL,
    period_to timestamp with time zone NOT NULL,
    outcome smallint NOT NULL,
    measured_ppm integer,
    target_ppm integer NOT NULL,
    observed_slots integer DEFAULT 0 NOT NULL,
    expected_slots integer DEFAULT 0 NOT NULL,
    excluded_slots integer DEFAULT 0 NOT NULL,
    deduction_id bigint,
    basis jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT po_availability_checks_check CHECK ((period_to > period_from))
);


--
-- Name: TABLE po_availability_checks; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_availability_checks IS 'D57 Z33 采购单每个考核期的平台实测可用率；低于目标且样本够时系统起草「待财务复核」扣款单（只起草不生效）';


--
-- Name: COLUMN po_availability_checks.outcome; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_availability_checks.outcome IS '1 达标 2 已起草扣款 3 样本不足 4 没有平台采购挂牌 5 时段内没有采购成本 6 开关关着只记结果 7 已有同期可用率扣款单不重复起草（A228）';


--
-- Name: po_deductions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_deductions (
    id bigint NOT NULL,
    deduction_no text NOT NULL,
    po_id bigint NOT NULL,
    supplier_id bigint NOT NULL,
    rule smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    auto boolean DEFAULT false NOT NULL,
    source_report_id bigint,
    period_from timestamp with time zone NOT NULL,
    period_to timestamp with time zone NOT NULL,
    basis jsonb DEFAULT '{}'::jsonb NOT NULL,
    evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    calc_amount bigint NOT NULL,
    amount bigint NOT NULL,
    reason text NOT NULL,
    created_by bigint,
    needs_super boolean DEFAULT false NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_note text,
    approved_by bigint,
    approved_at timestamp with time zone,
    appeal_deadline timestamp with time zone,
    appeal_reason text,
    appeal_files jsonb DEFAULT '[]'::jsonb NOT NULL,
    appealed_at timestamp with time zone,
    decided_by bigint,
    decided_at timestamp with time zone,
    decision_note text,
    effective_at timestamp with time zone,
    accepted boolean DEFAULT false NOT NULL,
    from_prepay bigint DEFAULT 0 NOT NULL,
    from_payable bigint DEFAULT 0 NOT NULL,
    to_receivable bigint DEFAULT 0 NOT NULL,
    recovered bigint DEFAULT 0 NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    statement_id bigint,
    refund_payment_id bigint,
    pay_due_at timestamp with time zone,
    reminded_at timestamp with time zone,
    overdue_at timestamp with time zone,
    auto_offset_at timestamp with time zone,
    remind_sent_at timestamp with time zone,
    CONSTRAINT po_deductions_amount_check CHECK (((amount > 0) AND ((amount % (10000)::bigint) = 0))),
    CONSTRAINT po_deductions_calc_amount_check CHECK ((calc_amount >= 0)),
    CONSTRAINT po_deductions_check CHECK ((period_to > period_from)),
    CONSTRAINT po_deductions_check1 CHECK ((recovered <= to_receivable)),
    CONSTRAINT po_deductions_check2 CHECK (((status <> 5) OR (((from_prepay + from_payable) + to_receivable) = amount))),
    CONSTRAINT po_deductions_from_payable_check CHECK ((from_payable >= 0)),
    CONSTRAINT po_deductions_from_prepay_check CHECK ((from_prepay >= 0)),
    CONSTRAINT po_deductions_recovered_check CHECK ((recovered >= 0)),
    CONSTRAINT po_deductions_status_check CHECK (((status >= 1) AND (status <= 7))),
    CONSTRAINT po_deductions_to_receivable_check CHECK ((to_receivable >= 0))
);


--
-- Name: TABLE po_deductions; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_deductions IS '平台采购质量扣款单（方案第 8 节）：运营发起 → 财务复核（超阈值再超管）→ 通知供应商限期申辩 → 生效；生效按预付 → 应付 → 追偿应收分摊';


--
-- Name: COLUMN po_deductions.rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.rule IS '1 availability 2 response 3 substitution 4 other 5 statement 对账单负净额转追偿（D44） 6 refund_overdue 退还未用预付逾期转追偿（D48）；5、6 系统生成，不计入 deduction_total';


--
-- Name: COLUMN po_deductions.statement_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.statement_id IS 'D44 rule = 5 时：净额为负、转成这笔追偿应收的采购对账单';


--
-- Name: COLUMN po_deductions.refund_payment_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.refund_payment_id IS 'D48 rule = 6 时：逾期、转成这笔追偿的退还未用预付批次';


--
-- Name: COLUMN po_deductions.pay_due_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.pay_due_at IS 'D48 追偿应收的付款期限（生效时 + po_recovery_pay_days；补期限通知晚于生效 1 小时以上的从通知时起算；rule 6 = 转追偿时刻）';


--
-- Name: COLUMN po_deductions.overdue_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.overdue_at IS 'D48 过了付款期限仍有未收回的时刻；有它且未收回时自动抵扣、限制结算申请与转入余额';


--
-- Name: COLUMN po_deductions.auto_offset_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.auto_offset_at IS 'D48 上次逾期自动抵扣的时刻（之后每 24 小时一次）';


--
-- Name: COLUMN po_deductions.remind_sent_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_deductions.remind_sent_at IS 'D57 Z34 申辩期满前 24 小时给供应商发「将自动生效」提醒的时刻';


--
-- Name: po_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_events (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    from_status smallint,
    to_status smallint,
    action text NOT NULL,
    actor_type smallint NOT NULL,
    actor_id bigint,
    note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: po_grade_reviews; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_grade_reviews (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    grade smallint NOT NULL,
    decision smallint NOT NULL,
    note text NOT NULL,
    staff_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT po_grade_reviews_decision_check CHECK ((decision = ANY (ARRAY[1, 2]))),
    CONSTRAINT po_grade_reviews_grade_check CHECK (((grade >= 1) AND (grade <= 4)))
);


--
-- Name: po_hold_consumed; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_hold_consumed (
    entry_id bigint NOT NULL,
    deduction_id bigint NOT NULL,
    recovery_ledger_id bigint NOT NULL,
    amount bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE po_hold_consumed; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_hold_consumed IS 'D48 暂挂抵扣整条消耗掉的开放市场明细（不再重新暂挂、不再抵扣）；每条暂挂抵扣：Σ amount = −调整明细金额，Σ amount − 抵扣额 = 带暂挂的余额明细';


--
-- Name: po_hold_consumed_review; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_hold_consumed_review (
    recovery_ledger_id bigint NOT NULL,
    deduction_id bigint NOT NULL,
    supplier_id bigint NOT NULL,
    expected bigint NOT NULL,
    matched bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    resolved_at timestamp with time zone,
    resolved_by bigint,
    note text
);


--
-- Name: TABLE po_hold_consumed_review; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_hold_consumed_review IS 'A122 上线前的暂挂抵扣、消耗明细认不全的台账（人工核对清单）；未核对完前该供应商不用暂挂收入抵扣追偿';


--
-- Name: po_ledger; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_ledger (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    kind smallint NOT NULL,
    amount bigint NOT NULL,
    payable_delta bigint DEFAULT 0 NOT NULL,
    balance_after bigint NOT NULL,
    payable_after bigint NOT NULL,
    ref_type text,
    ref_id bigint,
    record_n integer DEFAULT 0 NOT NULL,
    note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE po_ledger; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_ledger IS '预付台账：1 prepay 2 consume 3 payable 4 overshoot 5 offset 6 refund 7 payable_settle 8 extend 9 forfeit 10 refund_excess 11 deduct_prepay 12 deduct_payable 13 round_off 14 stmt_recovery 15 recovery_credit 16 refund_overdue';


--
-- Name: po_payments; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_payments (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    batch_no integer NOT NULL,
    kind smallint NOT NULL,
    amount bigint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    due_at timestamp with time zone,
    bank_ref text,
    voucher_key text,
    paid_on date,
    note text,
    fail_reason text,
    requested_by bigint,
    approved_by bigint,
    approved_at timestamp with time zone,
    registered_by bigint,
    registered_at timestamp with time zone,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deduction_id bigint,
    statement_id bigint,
    deadline_at timestamp with time zone,
    reminded_at timestamp with time zone,
    overdue_deduction_id bigint,
    CONSTRAINT po_payments_amount_check CHECK ((amount > 0)),
    CONSTRAINT po_payments_batch_no_check CHECK ((batch_no >= 1)),
    CONSTRAINT po_payments_status_check CHECK (((status >= 1) AND (status <= 6)))
);


--
-- Name: COLUMN po_payments.deadline_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_payments.deadline_at IS 'D48 退还未用预付批次的到账期限（生成时 + po_refund_pay_days；补期限通知晚于生成 1 小时以上的从通知时起算）；过期仍未到账转追偿';


--
-- Name: COLUMN po_payments.overdue_deduction_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_payments.overdue_deduction_id IS 'D48 逾期转成的追偿扣款单（rule = 6）';


--
-- Name: po_recovery_ledger; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_recovery_ledger (
    id bigint NOT NULL,
    deduction_id bigint NOT NULL,
    supplier_id bigint NOT NULL,
    kind smallint NOT NULL,
    amount bigint NOT NULL,
    ref_type text,
    ref_id bigint,
    note text,
    actor_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: COLUMN po_recovery_ledger.kind; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_recovery_ledger.kind IS '1 receivable + 2 cash − 3 deposit − 4 hold_offset − 5 round_off 关单时不足一分的尾差抹零 −（D43） 6 withdrawn 对账单作废重出撤回未收回的追偿 −（D44）';


--
-- Name: po_renewals; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_renewals (
    po_id bigint NOT NULL,
    draft_po_id bigint,
    outcome smallint NOT NULL,
    skipped jsonb DEFAULT '[]'::jsonb NOT NULL,
    note text,
    created_at timestamp with time zone NOT NULL,
    CONSTRAINT po_renewals_outcome_check CHECK ((outcome = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE po_renewals; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_renewals IS 'D61 Z30 采购单到期前 po_renewal_lead_days 天系统起草续采单（只起草不提交）；一单一行防重复';


--
-- Name: po_sale_price_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_sale_price_requests (
    id bigint NOT NULL,
    po_item_id bigint NOT NULL,
    price_in bigint NOT NULL,
    price_out bigint NOT NULL,
    price_cache_read bigint NOT NULL,
    price_cache_write bigint NOT NULL,
    floor_override boolean DEFAULT false NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    requested_by bigint NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_note text,
    price_version_id bigint,
    auto_rule text,
    CONSTRAINT po_sale_price_requests_price_cache_read_check CHECK (((price_cache_read >= 0) AND ((price_cache_read % (100)::bigint) = 0))),
    CONSTRAINT po_sale_price_requests_price_cache_write_check CHECK (((price_cache_write >= 0) AND ((price_cache_write % (100)::bigint) = 0))),
    CONSTRAINT po_sale_price_requests_price_in_check CHECK (((price_in > 0) AND ((price_in % (100)::bigint) = 0))),
    CONSTRAINT po_sale_price_requests_price_out_check CHECK (((price_out > 0) AND ((price_out % (100)::bigint) = 0))),
    CONSTRAINT po_sale_price_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: COLUMN po_sale_price_requests.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_sale_price_requests.auto_rule IS 'D57 Z35 系统按规则自动通过用的规则（为空 = 财务 / 超管人工复核）';


--
-- Name: po_statements; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_statements (
    id bigint NOT NULL,
    statement_no text NOT NULL,
    po_id bigint NOT NULL,
    supplier_id bigint NOT NULL,
    period_start date NOT NULL,
    period_end date NOT NULL,
    records bigint DEFAULT 0 NOT NULL,
    cost bigint DEFAULT 0 NOT NULL,
    deductions bigint DEFAULT 0 NOT NULL,
    offsets bigint DEFAULT 0 NOT NULL,
    other bigint DEFAULT 0 NOT NULL,
    carry_in bigint DEFAULT 0 NOT NULL,
    net_payable bigint DEFAULT 0 NOT NULL,
    carry_out bigint DEFAULT 0 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    confirm_deadline timestamp with time zone NOT NULL,
    confirmed_at timestamp with time zone,
    auto_confirmed boolean DEFAULT false NOT NULL,
    dispute_reason text,
    dispute_count integer DEFAULT 0 NOT NULL,
    resolve_note text,
    invoice_no text,
    invoice_amount bigint,
    invoice_tax_rate_ppm integer,
    invoice_date date,
    invoice_file_key text,
    invoice_registered_by bigint,
    invoice_registered_at timestamp with time zone,
    payment_id bigint,
    paid_at timestamp with time zone,
    replaced_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    opening bigint DEFAULT 0 NOT NULL,
    rounding bigint DEFAULT 0 NOT NULL,
    is_final boolean DEFAULT false NOT NULL,
    cover_from timestamp with time zone,
    cover_to timestamp with time zone,
    to_recovery bigint DEFAULT 0 NOT NULL,
    recovery_credit bigint DEFAULT 0 NOT NULL,
    recovery_deduction_id bigint,
    supplier_invoice_id bigint,
    invoice_code text,
    invoice_tax bigint,
    invoice_verify_status smallint,
    invoice_verify_note text,
    invoice_manual_reason text,
    invoice_check_id bigint,
    invoice_reminded_at timestamp with time zone,
    CONSTRAINT po_statements_carry_in_check CHECK ((carry_in <= 0)),
    CONSTRAINT po_statements_carry_out_check CHECK ((carry_out <= 0)),
    CONSTRAINT po_statements_check CHECK ((period_end > period_start)),
    CONSTRAINT po_statements_invoice_amount_check CHECK (((invoice_amount IS NULL) OR (invoice_amount >= 0))),
    CONSTRAINT po_statements_invoice_tax_rate_ppm_check CHECK (((invoice_tax_rate_ppm IS NULL) OR ((invoice_tax_rate_ppm >= 0) AND (invoice_tax_rate_ppm <= 1000000)))),
    CONSTRAINT po_statements_net_payable_check CHECK ((net_payable >= 0)),
    CONSTRAINT po_statements_status_check CHECK (((status >= 1) AND (status <= 6)))
);


--
-- Name: TABLE po_statements; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_statements IS '平台采购对账单（后付月结与允许超额的采购单，北京自然月）：供应商确认或提异议（逾期视为确认）→ 财务登记专票 → 付款';


--
-- Name: COLUMN po_statements.opening; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.opening IS 'A99 期初应付（对账单起算时已有的应付，只在第一张对账单上）';


--
-- Name: COLUMN po_statements.rounding; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.rounding IS 'D43 应付净额四舍五入到分的差额（净额 − 未舍入的金额，同时记一笔 round_off 台账）';


--
-- Name: COLUMN po_statements.is_final; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.is_final IS 'D43 期末对账单（终止、到期结清时立即出，覆盖 cover_from 到 cover_to）';


--
-- Name: COLUMN po_statements.to_recovery; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.to_recovery IS 'D44 净额为负、确认时转成追偿应收的金额（到分）；转后 carry_out = 0、净额 0 已结清';


--
-- Name: COLUMN po_statements.recovery_credit; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.recovery_credit IS 'D44 作废重出时原单已收回的追偿（平台多收的），计入本单应付（采购单台账 recovery_credit）';


--
-- Name: COLUMN po_statements.recovery_deduction_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.recovery_deduction_id IS 'D44 转追偿时生成的扣款单（rule = 5 statement）';


--
-- Name: COLUMN po_statements.invoice_tax; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.invoice_tax IS 'D49 专票税额（微元）；D49 之前登记的为空，生成进项税时按价税合计 × 税率 ÷ (1 + 税率) 算';


--
-- Name: COLUMN po_statements.invoice_verify_status; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.invoice_verify_status IS 'D49 登记时的查验结论，取值同 po_supplier_invoices.verify_status；D49 之前登记的为空';


--
-- Name: COLUMN po_statements.invoice_reminded_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_statements.invoice_reminded_at IS 'D84 采购对账单确认后提醒供应商开票的最近一次时刻（每 3 天一次；确认超过 30 天仍没开票才回到员工待办）';


--
-- Name: po_stmt_claims; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_stmt_claims (
    ledger_id bigint NOT NULL,
    statement_id bigint,
    po_id bigint NOT NULL
);


--
-- Name: TABLE po_stmt_claims; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_stmt_claims IS 'D43 期末采购对账单认领的台账（每条台账最多被一张未作废的期末对账单算过）';


--
-- Name: po_supplier_invoices; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE po_supplier_invoices (
    id bigint NOT NULL,
    statement_id bigint NOT NULL,
    po_id bigint NOT NULL,
    supplier_id bigint NOT NULL,
    invoice_code text DEFAULT ''::text NOT NULL,
    invoice_number text NOT NULL,
    amount bigint NOT NULL,
    tax bigint NOT NULL,
    total bigint NOT NULL,
    invoice_date date NOT NULL,
    file_key text NOT NULL,
    file_name text DEFAULT ''::text NOT NULL,
    status smallint NOT NULL,
    verify_status smallint NOT NULL,
    verify_note text,
    verified_at timestamp with time zone,
    manual_checked boolean DEFAULT false NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    check_code text,
    manual_reason text,
    last_check_id bigint,
    auto_rule text,
    recheck_requested_at timestamp with time zone,
    recheck_reason text,
    CONSTRAINT po_supplier_invoices_amount_check CHECK ((amount > 0)),
    CONSTRAINT po_supplier_invoices_check CHECK ((total = (amount + tax))),
    CONSTRAINT po_supplier_invoices_status_check CHECK (((status >= 1) AND (status <= 4))),
    CONSTRAINT po_supplier_invoices_tax_check CHECK ((tax >= 0))
);


--
-- Name: TABLE po_supplier_invoices; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE po_supplier_invoices IS '供应商自助上传的采购对账单专票（D47）：财务核对确认后视同专票登记；verify_status 由发票查验模块回写';


--
-- Name: COLUMN po_supplier_invoices.verify_status; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_supplier_invoices.verify_status IS '1 待查验 2 查验一致 3 查验不符 4 查验失败（服务不可用，可人工核对） 5 发票无效（作废 / 红冲 / 查无此票） 6 需人工核对（缺开票方或购买方的比对依据，A128）';


--
-- Name: COLUMN po_supplier_invoices.check_code; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_supplier_invoices.check_code IS 'D49 校验码后 6 位（普票查验要，专票可不填）';


--
-- Name: COLUMN po_supplier_invoices.manual_reason; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_supplier_invoices.manual_reason IS 'D49 查验服务不可用时财务人工核对后确认写的原因';


--
-- Name: COLUMN po_supplier_invoices.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_supplier_invoices.auto_rule IS 'D51 Z31 系统自动确认 / 自动驳回用的规则（为空 = 财务人工核对）';


--
-- Name: COLUMN po_supplier_invoices.recheck_requested_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN po_supplier_invoices.recheck_requested_at IS 'D51 Z31 被系统自动驳回后供应商申请人工查验的时间（回到待财务核对，财务人工查验后可确认）';


--
-- Name: project_billed_seq; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE project_billed_seq (
    project_id bigint NOT NULL,
    billed_seq bigint DEFAULT 0 NOT NULL
);


--
-- Name: TABLE project_billed_seq; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE project_billed_seq IS '项目已入账用量记录的计数（00 A393），只作项目预算预警的变化信号';


--
-- Name: project_budget_scans; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE project_budget_scans (
    project_id bigint NOT NULL,
    scanned_used bigint NOT NULL,
    project_version bigint NOT NULL,
    scanned_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: COLUMN project_budget_scans.scanned_used; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN project_budget_scans.scanned_used IS '上次扫描时的 project_billed_seq.billed_seq（00 A393 修正：原为项目内 Key 的 quota_used 之和）';


--
-- Name: projects; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE projects (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    name text NOT NULL,
    note text,
    budget_period smallint DEFAULT 0 NOT NULL,
    budget_limit_micros bigint,
    alert_thresholds_ppm integer[] DEFAULT '{800000,1000000}'::integer[] NOT NULL,
    official_only boolean DEFAULT false NOT NULL,
    self_only boolean DEFAULT false NOT NULL,
    model_scope text[],
    archived_at timestamp with time zone,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT projects_budget_limit_micros_check CHECK (((budget_limit_micros IS NULL) OR (budget_limit_micros > 0))),
    CONSTRAINT projects_budget_period_check CHECK (((budget_period >= 0) AND (budget_period <= 3))),
    CONSTRAINT projects_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 40))),
    CONSTRAINT projects_note_check CHECK (((note IS NULL) OR (char_length(note) <= 200)))
);


--
-- Name: purchase_order_items; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE purchase_order_items (
    id bigint NOT NULL,
    po_id bigint NOT NULL,
    asset_id bigint NOT NULL,
    model_code text NOT NULL,
    source_listing_id bigint NOT NULL,
    price_mode smallint DEFAULT 1 NOT NULL,
    cost_in bigint NOT NULL,
    cost_out bigint NOT NULL,
    cost_cache_read bigint NOT NULL,
    cost_cache_write bigint NOT NULL,
    sale_in bigint NOT NULL,
    sale_out bigint NOT NULL,
    sale_cache_read bigint NOT NULL,
    sale_cache_write bigint NOT NULL,
    sale_floor_override boolean DEFAULT false NOT NULL,
    reserved_rpm integer NOT NULL,
    reserved_tpm integer NOT NULL,
    exclusive boolean DEFAULT false NOT NULL,
    live boolean DEFAULT false NOT NULL,
    reserve_active boolean DEFAULT false NOT NULL,
    platform_listing_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    discount_ppm integer,
    ref_in bigint,
    ref_out bigint,
    ref_cache_read bigint,
    ref_cache_write bigint,
    ref_locked_at timestamp with time zone,
    CONSTRAINT purchase_order_items_cost_cache_read_check CHECK (((cost_cache_read >= 0) AND ((cost_cache_read % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_cost_cache_write_check CHECK (((cost_cache_write >= 0) AND ((cost_cache_write % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_cost_in_check CHECK (((cost_in >= 0) AND ((cost_in % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_cost_out_check CHECK (((cost_out >= 0) AND ((cost_out % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_reserved_rpm_check CHECK ((reserved_rpm > 0)),
    CONSTRAINT purchase_order_items_reserved_tpm_check CHECK ((reserved_tpm > 0)),
    CONSTRAINT purchase_order_items_sale_cache_read_check CHECK (((sale_cache_read >= 0) AND ((sale_cache_read % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_sale_cache_write_check CHECK (((sale_cache_write >= 0) AND ((sale_cache_write % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_sale_in_check CHECK (((sale_in >= 0) AND ((sale_in % (100)::bigint) = 0))),
    CONSTRAINT purchase_order_items_sale_out_check CHECK (((sale_out >= 0) AND ((sale_out % (100)::bigint) = 0)))
);


--
-- Name: purchase_orders; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE purchase_orders (
    id bigint NOT NULL,
    po_no text NOT NULL,
    supplier_id bigint NOT NULL,
    source smallint DEFAULT 1 NOT NULL,
    supplier_type smallint DEFAULT 3 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    payment_terms smallint NOT NULL,
    prepay_total bigint DEFAULT 0 NOT NULL,
    tranche_amount bigint,
    tranche_trigger_ppm integer DEFAULT 800000 NOT NULL,
    low_balance_alert bigint DEFAULT 0 NOT NULL,
    valid_from timestamp with time zone NOT NULL,
    valid_to timestamp with time zone NOT NULL,
    unused_policy smallint DEFAULT 1 NOT NULL,
    extend_days integer DEFAULT 30 NOT NULL,
    extended_at timestamp with time zone,
    overage_allowed boolean DEFAULT false NOT NULL,
    quality_terms text DEFAULT ''::text NOT NULL,
    data_terms jsonb DEFAULT '{}'::jsonb NOT NULL,
    remark text DEFAULT ''::text NOT NULL,
    payout_account_id bigint,
    payout_snapshot jsonb,
    created_by bigint,
    submitted_at timestamp with time zone,
    needs_super boolean DEFAULT false NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    approved_by bigint,
    approved_at timestamp with time zone,
    return_reason text,
    agreement_id bigint,
    agreement_version text,
    supplier_confirmed_at timestamp with time zone,
    supplier_signed_by bigint,
    supplier_reject_reason text,
    display_consent boolean DEFAULT false NOT NULL,
    display_name text,
    prepay_paid bigint DEFAULT 0 NOT NULL,
    consumed bigint DEFAULT 0 NOT NULL,
    refunded bigint DEFAULT 0 NOT NULL,
    forfeited bigint DEFAULT 0 NOT NULL,
    recovered bigint DEFAULT 0 NOT NULL,
    prepay_balance bigint DEFAULT 0 NOT NULL,
    payable_total bigint DEFAULT 0 NOT NULL,
    payable_offset bigint DEFAULT 0 NOT NULL,
    payable_settled bigint DEFAULT 0 NOT NULL,
    payable_balance bigint DEFAULT 0 NOT NULL,
    overshoot_total bigint DEFAULT 0 NOT NULL,
    sale_gross bigint DEFAULT 0 NOT NULL,
    low_balance_alerted_at timestamp with time zone,
    invariant_failed_at timestamp with time zone,
    confirm_deadline timestamp with time zone,
    going_live_at timestamp with time zone,
    activated_at timestamp with time zone,
    exhausted_at timestamp with time zone,
    settling_at timestamp with time zone,
    closed_at timestamp with time zone,
    terminated_at timestamp with time zone,
    terminate_reason text,
    canceled_at timestamp with time zone,
    cancel_reason text,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    quality_rules jsonb DEFAULT '{}'::jsonb NOT NULL,
    payable_deducted bigint DEFAULT 0 NOT NULL,
    deduction_total bigint DEFAULT 0 NOT NULL,
    deposit_required bigint DEFAULT 0 NOT NULL,
    deposit_received bigint DEFAULT 0 NOT NULL,
    deposit_used bigint DEFAULT 0 NOT NULL,
    deposit_refunded bigint DEFAULT 0 NOT NULL,
    terminate_suggested_at timestamp with time zone,
    terminate_suggest_reason text,
    tranche_held_at timestamp with time zone,
    stmt_since timestamp with time zone,
    stmt_opening bigint DEFAULT 0 NOT NULL,
    prepay_round_off bigint DEFAULT 0 NOT NULL,
    payable_round_off bigint DEFAULT 0 NOT NULL,
    stmt_final_at timestamp with time zone,
    legacy_tail_fix boolean DEFAULT false NOT NULL,
    payable_stmt_recovery bigint DEFAULT 0 NOT NULL,
    related_hit jsonb,
    supplier_app_id bigint,
    refund_overdue bigint DEFAULT 0 NOT NULL,
    CONSTRAINT purchase_orders_check CHECK ((valid_to > valid_from)),
    CONSTRAINT purchase_orders_check1 CHECK (((payment_terms = 3) = (prepay_total = 0))),
    CONSTRAINT purchase_orders_check2 CHECK (((payment_terms <> 2) OR (tranche_amount IS NOT NULL))),
    CONSTRAINT purchase_orders_consumed_check CHECK ((consumed >= 0)),
    CONSTRAINT purchase_orders_extend_days_check CHECK (((extend_days >= 1) AND (extend_days <= 365))),
    CONSTRAINT purchase_orders_forfeited_check CHECK ((forfeited >= 0)),
    CONSTRAINT purchase_orders_low_balance_alert_check CHECK ((low_balance_alert >= 0)),
    CONSTRAINT purchase_orders_overshoot_total_check CHECK ((overshoot_total >= 0)),
    CONSTRAINT purchase_orders_payable_balance_check CHECK ((payable_balance >= 0)),
    CONSTRAINT purchase_orders_payable_offset_check CHECK ((payable_offset >= 0)),
    CONSTRAINT purchase_orders_payable_settled_check CHECK ((payable_settled >= 0)),
    CONSTRAINT purchase_orders_payable_total_check CHECK ((payable_total >= 0)),
    CONSTRAINT purchase_orders_payment_terms_check CHECK ((payment_terms = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT purchase_orders_prepay_balance_check CHECK ((prepay_balance >= 0)),
    CONSTRAINT purchase_orders_prepay_paid_check CHECK ((prepay_paid >= 0)),
    CONSTRAINT purchase_orders_prepay_total_check CHECK ((prepay_total >= 0)),
    CONSTRAINT purchase_orders_recovered_check CHECK ((recovered >= 0)),
    CONSTRAINT purchase_orders_refunded_check CHECK ((refunded >= 0)),
    CONSTRAINT purchase_orders_source_check CHECK ((source = ANY (ARRAY[1, 2]))),
    CONSTRAINT purchase_orders_status_check CHECK (((status >= 1) AND (status <= 11))),
    CONSTRAINT purchase_orders_supplier_type_check CHECK ((supplier_type = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT purchase_orders_tranche_amount_check CHECK (((tranche_amount IS NULL) OR (tranche_amount > 0))),
    CONSTRAINT purchase_orders_tranche_trigger_ppm_check CHECK (((tranche_trigger_ppm >= 1) AND (tranche_trigger_ppm <= 1000000))),
    CONSTRAINT purchase_orders_unused_policy_check CHECK ((unused_policy = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE purchase_orders; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE purchase_orders IS '平台采购单（方案第 3 节）；status：1 draft 2 approving 3 supplier_confirming 4 paying 5 going_live 6 active 7 exhausted 8 settling 9 closed 10 terminated 11 canceled';


--
-- Name: COLUMN purchase_orders.created_by; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.created_by IS 'staff.id；为空 = 系统起草（D51 Z29 入驻通过自动生成的草稿）';


--
-- Name: COLUMN purchase_orders.quality_rules; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.quality_rules IS '结构化质量扣款规则（方案第 8 节）：availability / response / substitution，见 procurement.QualityRules';


--
-- Name: COLUMN purchase_orders.stmt_since; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.stmt_since IS 'A99 采购对账单起算时刻（后付为空时按上线时间；预付单打开允许超额时写入）；非空后一直按对账单付款';


--
-- Name: COLUMN purchase_orders.stmt_opening; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.stmt_opening IS 'A99 起算时已有、未建结清批次的应付余额，记进第一张对账单的期初应付';


--
-- Name: COLUMN purchase_orders.prepay_round_off; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.prepay_round_off IS 'D43 预付余额尾差抹零累计（= round_off 台账 amount 之和）';


--
-- Name: COLUMN purchase_orders.payable_round_off; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.payable_round_off IS 'D43 应付尾差累计（= round_off 台账 payable_delta 之和：对账单四舍五入差额 + 关单抹零）';


--
-- Name: COLUMN purchase_orders.stmt_final_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.stmt_final_at IS 'D43 期末对账单已出（或终止、结清时没有要出的）的时刻；非空后不再出月度对账单';


--
-- Name: COLUMN purchase_orders.legacy_tail_fix; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.legacy_tail_fix IS 'D43 迁移时已结清 / 已终止的存量单子，procurement.monitor 按新规则处理一次后清掉';


--
-- Name: COLUMN purchase_orders.payable_stmt_recovery; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.payable_stmt_recovery IS 'D44 对账单负净额转追偿与已收回追偿抵入的应付累计（= 台账 kind 14、15 payable_delta 之和），进 7.3 应付余额公式';


--
-- Name: COLUMN purchase_orders.refund_overdue; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN purchase_orders.refund_overdue IS 'D48 退还批次逾期、转成追偿应收的未用预付累计（= −po_ledger kind 16 之和），进 7.3 预付余额公式';


--
-- Name: recharge_order_handoffs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE recharge_order_handoffs (
    id bigint NOT NULL,
    order_id bigint NOT NULL,
    note text NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_at timestamp with time zone,
    closed_by bigint,
    close_note text,
    CONSTRAINT recharge_order_handoffs_check CHECK (((closed_at IS NULL) = (close_note IS NULL))),
    CONSTRAINT recharge_order_handoffs_note_check CHECK ((length(note) > 0))
);


--
-- Name: TABLE recharge_order_handoffs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE recharge_order_handoffs IS 'A389 充值单转人工（不改订单状态；未关闭的进财务待办 recharge_handoffs）';


--
-- Name: recharge_orders; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE recharge_orders (
    id bigint NOT NULL,
    order_no text NOT NULL,
    user_id bigint NOT NULL,
    amount bigint NOT NULL,
    gift_amount bigint DEFAULT 0 NOT NULL,
    channel smallint NOT NULL,
    channel_trade_no text,
    payer_account_hash text,
    voucher_key text,
    status smallint DEFAULT 1 NOT NULL,
    refunded_amount bigint DEFAULT 0 NOT NULL,
    confirmed_by bigint,
    confirm_submitted_at timestamp with time zone,
    confirm_reviewed_by bigint,
    paid_at timestamp with time zone,
    expired_at timestamp with time zone,
    client_ip inet,
    entry smallint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    paid_amount bigint,
    close_reason text,
    abnormal_reason text,
    confirm_payload jsonb,
    voucher_submitted_at timestamp with time zone,
    query_count smallint DEFAULT 0 NOT NULL,
    last_query_at timestamp with time zone,
    repaired_by bigint,
    repair_note text,
    voucher_keys text[] DEFAULT '{}'::text[] NOT NULL,
    abnormal_auto_at timestamp with time zone,
    abnormal_auto_note text,
    abnormal_auto_tried_at timestamp with time zone,
    confirm_source text,
    CONSTRAINT recharge_orders_amount_check CHECK (((amount > 0) AND ((amount % (10000)::bigint) = 0))),
    CONSTRAINT recharge_orders_channel_check CHECK ((channel = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT recharge_orders_gift_amount_check CHECK ((gift_amount >= 0)),
    CONSTRAINT recharge_orders_paid_amount_check CHECK (((paid_amount IS NULL) OR (paid_amount > 0))),
    CONSTRAINT recharge_orders_refunded_amount_check CHECK (((refunded_amount >= 0) AND (refunded_amount <= GREATEST(amount, COALESCE(paid_amount, (0)::bigint))))),
    CONSTRAINT recharge_orders_status_check CHECK (((status >= 1) AND (status <= 7)))
);


--
-- Name: COLUMN recharge_orders.voucher_keys; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_orders.voucher_keys IS '对公转账凭证对象键（1–3 个，第一个同 voucher_key）';


--
-- Name: COLUMN recharge_orders.abnormal_auto_note; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_orders.abnormal_auto_note IS 'D56 Z18 系统处理异常单的结果：自动补单入账 / 自动原路退回 / 留给财务的原因';


--
-- Name: COLUMN recharge_orders.abnormal_auto_tried_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_orders.abnormal_auto_tried_at IS 'A218 Z18 系统上次看过这张异常单的时间（每轮按它轮转，为空 = 还没看过）';


--
-- Name: COLUMN recharge_orders.confirm_source; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_orders.confirm_source IS 'D59 Z20 对公入账经办记录的来源：bank_import:<导入单号>#<行号>（导入流水生成）；为空 = 财务手填';


--
-- Name: recharge_refunds; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE recharge_refunds (
    id bigint NOT NULL,
    refund_no text NOT NULL,
    order_id bigint NOT NULL,
    user_id bigint NOT NULL,
    requested_amount bigint NOT NULL,
    refundable_amount bigint,
    gift_clawback bigint DEFAULT 0 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    settle_wait_until timestamp with time zone NOT NULL,
    channel_refund_no text,
    reviewer_id bigint,
    reject_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    focus_review boolean DEFAULT false NOT NULL,
    focus_reason text,
    cash_at_request bigint,
    cash_at_settle bigint,
    settled_at timestamp with time zone,
    channel_error text,
    gift_clawed bigint DEFAULT 0 NOT NULL,
    auto_rule text,
    auto_checked_at timestamp with time zone,
    manual_reason text,
    retry_count smallint DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    batch_no text,
    keys_paused boolean DEFAULT true NOT NULL,
    held_amount bigint DEFAULT 0 NOT NULL,
    hold_ref_id bigint,
    disputed_at_settle bigint,
    CONSTRAINT recharge_refunds_gift_clawed_check CHECK ((gift_clawed >= 0)),
    CONSTRAINT recharge_refunds_requested_amount_check CHECK (((requested_amount > 0) AND ((requested_amount % (10000)::bigint) = 0))),
    CONSTRAINT recharge_refunds_status_check CHECK (((status >= 1) AND (status <= 6)))
);


--
-- Name: COLUMN recharge_refunds.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.auto_rule IS 'D56 系统处理用的规则：recharge_refund.auto_approve（Z16 直接原路退）/ recharge_refund.auto_retry（Z17 自动重试）；为空 = 财务操作';


--
-- Name: COLUMN recharge_refunds.manual_reason; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.manual_reason IS 'D56 Z16 没有自动退、留给财务审核的原因（逐条，中文）';


--
-- Name: COLUMN recharge_refunds.retry_count; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.retry_count IS 'D56 Z17 系统已自动重试的次数（最多 3 次）';


--
-- Name: COLUMN recharge_refunds.batch_no; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.batch_no IS 'D62 T-B7「退回全部可退余额」的批次号（同一批共用，只等一次在途结算）；为空 = 逐单申请';


--
-- Name: COLUMN recharge_refunds.keys_paused; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.keys_paused IS 'D62 T-B7 等待在途结算期间是否暂停该买家全部 Key（false = 申请时已冻结申请额、不停 Key）';


--
-- Name: COLUMN recharge_refunds.held_amount; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.held_amount IS 'D62 T-B7 不停 Key 的退款单申请时就冻结的金额（微元）；暂停 Key 的为 0';


--
-- Name: COLUMN recharge_refunds.hold_ref_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.hold_ref_id IS 'D62 T-B7 申请时冻结流水的 ref_id（ref_type = 3 充值退款单）；暂停 Key 的为空';


--
-- Name: COLUMN recharge_refunds.disputed_at_settle; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_refunds.disputed_at_settle IS 'D62 T-B8 重算时已从可退额扣掉的争议中金额（微元）；财务通过前只核这之后新增的争议';


--
-- Name: recharge_returns; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE recharge_returns (
    id bigint NOT NULL,
    return_no text NOT NULL,
    order_id bigint NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    channel smallint NOT NULL,
    channel_trade_no text NOT NULL,
    amount bigint NOT NULL,
    paid_at timestamp with time zone,
    payer_account_hash text,
    status smallint NOT NULL,
    channel_refund_no text,
    channel_error text,
    note text,
    created_by bigint,
    handled_by bigint,
    handled_at timestamp with time zone,
    done_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    auto_rule text,
    next_retry_at timestamp with time zone,
    retry_count smallint DEFAULT 0 NOT NULL,
    CONSTRAINT recharge_returns_amount_check CHECK ((amount > 0)),
    CONSTRAINT recharge_returns_check CHECK (((status <> ALL (ARRAY[3, 5])) OR (done_at IS NOT NULL))),
    CONSTRAINT recharge_returns_kind_check CHECK ((kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT recharge_returns_status_check CHECK (((status >= 1) AND (status <= 5)))
);


--
-- Name: TABLE recharge_returns; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE recharge_returns IS 'D51 原路退回单：异常订单退回（T-F5）与重复支付（T-F6 / Z19）；只退渠道实收，不碰钱包';


--
-- Name: COLUMN recharge_returns.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_returns.auto_rule IS 'D56 系统自动原路退回用的规则（Z18 recharge.abnormal_auto_return、Z19 recharge.duplicate_auto_return）；为空 = 财务操作';


--
-- Name: COLUMN recharge_returns.next_retry_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_returns.next_retry_at IS 'D84 原路退回失败（可重试类别）后下一次自动重试的时间；为空 = 不再自动重试（已转人工或已完成）';


--
-- Name: COLUMN recharge_returns.retry_count; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN recharge_returns.retry_count IS 'D84 已自动重试次数（最多 3 次）';


--
-- Name: reconcile_diffs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE reconcile_diffs (
    id bigint NOT NULL,
    run_id bigint,
    kind smallint NOT NULL,
    litellm_call_id text NOT NULL,
    usage_record_id bigint,
    listing_id bigint,
    detail jsonb DEFAULT '{}'::jsonb NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    resolution text,
    resolve_action text,
    resolved_by bigint,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    auto_rule text,
    CONSTRAINT reconcile_diffs_kind_check CHECK (((kind >= 1) AND (kind <= 4))),
    CONSTRAINT reconcile_diffs_status_check CHECK ((status = ANY (ARRAY[1, 2])))
);


--
-- Name: COLUMN reconcile_diffs.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN reconcile_diffs.auto_rule IS 'D57 Z27 系统自动关闭用的规则（补录一致 / 容差关闭；为空 = 财务处理）';


--
-- Name: reconcile_listing_gaps; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE reconcile_listing_gaps (
    listing_id bigint NOT NULL,
    day date NOT NULL,
    run_id bigint,
    gateway_n bigint DEFAULT 0 NOT NULL,
    spendlogs_n bigint DEFAULT 0 NOT NULL,
    missing_n bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: reconcile_runs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE reconcile_runs (
    id bigint NOT NULL,
    kind smallint NOT NULL,
    window_start timestamp with time zone NOT NULL,
    window_end timestamp with time zone NOT NULL,
    scanned integer DEFAULT 0 NOT NULL,
    backfilled integer DEFAULT 0 NOT NULL,
    mismatched integer DEFAULT 0 NOT NULL,
    callback_only integer DEFAULT 0 NOT NULL,
    amount_diff bigint DEFAULT 0 NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone
);


--
-- Name: referral_rewards; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE referral_rewards (
    id bigint NOT NULL,
    inviter_id bigint NOT NULL,
    invitee_id bigint NOT NULL,
    order_id bigint,
    status smallint NOT NULL,
    skip_reason text,
    inviter_amount bigint DEFAULT 0 NOT NULL,
    invitee_amount bigint DEFAULT 0 NOT NULL,
    inviter_skip_reason text,
    evidence jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT referral_rewards_check CHECK (((status = 2) = (skip_reason IS NOT NULL))),
    CONSTRAINT referral_rewards_check1 CHECK (((status = 1) OR ((inviter_amount = 0) AND (invitee_amount = 0)))),
    CONSTRAINT referral_rewards_invitee_amount_check CHECK ((invitee_amount >= 0)),
    CONSTRAINT referral_rewards_inviter_amount_check CHECK ((inviter_amount >= 0)),
    CONSTRAINT referral_rewards_status_check CHECK ((status = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE referral_rewards; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE referral_rewards IS '00 A390 邀请奖励：每个被邀请人至多一行，被邀请人首次实付后由定时任务判断发放';


--
-- Name: related_party_links; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE related_party_links (
    id bigint NOT NULL,
    buyer_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    signal smallint NOT NULL,
    evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    applicant_id bigint,
    reviewer_id bigint,
    review_note text,
    decided_at timestamp with time zone,
    detected_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    pending_action smallint,
    requested_at timestamp with time zone,
    requested_note text,
    CONSTRAINT related_party_links_pending_action_check CHECK ((pending_action = ANY (ARRAY[1, 2])))
);


--
-- Name: request_meters; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE request_meters (
    request_id text NOT NULL,
    listing_id bigint,
    model_code text NOT NULL,
    in_count bigint,
    out_count bigint,
    count_method smallint,
    count_skipped boolean DEFAULT false NOT NULL,
    upstream_in bigint,
    upstream_out bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    call_type smallint,
    is_stream boolean DEFAULT false NOT NULL,
    usage_seen boolean DEFAULT false NOT NULL,
    upstream_cache_read bigint,
    upstream_cache_write bigint,
    upstream_reasoning bigint,
    engine_cost_raw text,
    content_forwarded boolean DEFAULT false NOT NULL,
    client_disconnected boolean DEFAULT false NOT NULL,
    status_code smallint,
    started_at timestamp with time zone,
    ended_at timestamp with time zone,
    ttft_ms integer,
    user_id bigint,
    api_key_id bigint,
    client_ip inet,
    base_request_id text,
    attempt smallint DEFAULT 0 NOT NULL,
    pinned boolean DEFAULT false NOT NULL,
    restricted boolean DEFAULT false NOT NULL,
    protocol_converted boolean DEFAULT false NOT NULL,
    max_tokens_capped integer,
    error_code text,
    billed_at timestamp with time zone,
    overhead_in bigint,
    overhead_bearer smallint,
    in_uncalibrated boolean DEFAULT false NOT NULL,
    out_uncalibrated boolean DEFAULT false NOT NULL,
    group_failed boolean DEFAULT false NOT NULL,
    fallback_listing_id bigint,
    overhead_min_in bigint,
    out_reasoning bigint,
    client_request_id text,
    usage_tag text,
    project_id bigint,
    safety_blocked smallint DEFAULT 0 NOT NULL,
    CONSTRAINT request_meters_safety_blocked_check CHECK ((safety_blocked = ANY (ARRAY[0, 1, 2])))
)
PARTITION BY RANGE (created_at);


--
-- Name: TABLE request_meters; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE request_meters IS '网关用量记录：入账的权威来源（A36、V12），同时承载平台计数；不含正文。upstream_in 不含缓存。记录丢失的请求由回调或 SpendLogs 补录，补录时 count_skipped = true';


--
-- Name: COLUMN request_meters.listing_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.listing_id IS '响应头 x-litellm-model-id 对应的挂牌';


--
-- Name: COLUMN request_meters.created_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.created_at IS '分区键；网关写入时取请求开始时刻（与 started_at 相同），重复投递按 (request_id, created_at) 去重';


--
-- Name: COLUMN request_meters.billed_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.billed_at IS '入账完成时刻（billing 写；空 = 尚未入账或在待补录）';


--
-- Name: COLUMN request_meters.overhead_in; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.overhead_in IS '请求时命中挂牌的生效附加量快照（网关写）；NULL = 旧行或没有命中挂牌，按 0 处理';


--
-- Name: COLUMN request_meters.overhead_bearer; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.overhead_bearer IS '请求时命中挂牌的附加量承担方式快照（enum.Overhead*）';


--
-- Name: COLUMN request_meters.in_uncalibrated; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.in_uncalibrated IS '输入侧平台计数没有校准（00 A55）：交叉校验对输入侧只记录、不改判、不计入超容差';


--
-- Name: COLUMN request_meters.out_uncalibrated; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.out_uncalibrated IS '输出侧平台计数没有校准（00 A55）';


--
-- Name: COLUMN request_meters.group_failed; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.group_failed IS '智能路由整组失败：组内选路、引擎回 429 / 5xx 且没带 x-litellm-model-id（00 D22）';


--
-- Name: COLUMN request_meters.fallback_listing_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.fallback_listing_id IS '整组失败时网关候选里的首选挂牌（route_tier 最小一层里 weight 最大）；引擎失败回调也拿不到归因时用它';


--
-- Name: COLUMN request_meters.overhead_min_in; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.overhead_min_in IS '请求时命中挂牌的生效附加量分布 min 快照（00 A55（5））：输入侧计数没校准、seller 承担时扣减下限；NULL = 旧行，不设下限';


--
-- Name: COLUMN request_meters.out_reasoning; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.out_reasoning IS 'out_count 里可见推理（reasoning_content、thinking）的平台计数（00 A63（10））；NULL = 没有可见推理或旧行';


--
-- Name: COLUMN request_meters.client_request_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.client_request_id IS '买家自带的 X-Request-Id（清洗后最长 128 个可打印 ASCII 字符）；空 = 没带（00 A390）';


--
-- Name: COLUMN request_meters.usage_tag; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.usage_tag IS '买家用量标签：X-ST-Tag 优先，其次请求体 user（Anthropic 为 metadata.user_id）；清洗后最长 64 字符；空 = 没带（00 A390）';


--
-- Name: COLUMN request_meters.project_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.project_id IS '请求时这把 Key 所属的项目（00 A393）；NULL = 未分组';


--
-- Name: COLUMN request_meters.safety_blocked; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN request_meters.safety_blocked IS '00 D74 内容安全：0 无 1 输入命中（不转发、不计费） 2 输出命中（中断，按上游实际用量计费）';


--
-- Name: risk_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE risk_events (
    id bigint NOT NULL,
    rule_code text NOT NULL,
    subject_type smallint NOT NULL,
    subject_id bigint NOT NULL,
    evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    action smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    reviewer_id bigint,
    review_note text,
    reviewed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    dedupe_key text,
    auto_rule text,
    auto_repeat_at timestamp with time zone
);


--
-- Name: COLUMN risk_events.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN risk_events.auto_rule IS 'D50 Z25 系统自动关闭用的规则（record_only / alert_recovered / pause_lifted）；为空 = 人工处理';


--
-- Name: COLUMN risk_events.auto_repeat_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN risk_events.auto_repeat_at IS 'D50 同一对象同一规则 7 天内已自动关闭 3 次，这一条转人工的时间（待办标「反复出现」）';


--
-- Name: routing_prefs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE routing_prefs (
    user_id bigint NOT NULL,
    route_source smallint DEFAULT 1 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    allow_overhead boolean DEFAULT false NOT NULL,
    self_only boolean DEFAULT false NOT NULL,
    route_prefs jsonb,
    CONSTRAINT routing_prefs_route_source_check CHECK ((route_source = ANY (ARRAY[1, 2])))
);


--
-- Name: COLUMN routing_prefs.allow_overhead; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN routing_prefs.allow_overhead IS '智能路由是否可选附加提示词计入（overhead_bearer=2）的挂牌；「模型@短码」指定不受限';


--
-- Name: COLUMN routing_prefs.self_only; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN routing_prefs.self_only IS '只用自营挂牌（方案 6.3；账号级）';


--
-- Name: COLUMN routing_prefs.route_prefs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN routing_prefs.route_prefs IS '账号级路由偏好补齐（00 A391）：排除卖家、单价上限、排序、只用不留存 / 不训练；NULL = 没设';


--
-- Name: seller_balances; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_balances (
    seller_id bigint NOT NULL,
    pending bigint DEFAULT 0 NOT NULL,
    payable bigint DEFAULT 0 NOT NULL,
    requested bigint DEFAULT 0 NOT NULL,
    settled bigint DEFAULT 0 NOT NULL,
    transferred bigint DEFAULT 0 NOT NULL,
    debt bigint DEFAULT 0 NOT NULL,
    deposit bigint DEFAULT 0 NOT NULL,
    posted_through bigint DEFAULT 0 NOT NULL,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: seller_case_holds; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_case_holds (
    case_id bigint NOT NULL,
    entry_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    released_at timestamp with time zone
);


--
-- Name: TABLE seller_case_holds; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_case_holds IS '认定程序给涉事结算明细打的 investigation 暂挂（只记本程序打上的）';


--
-- Name: seller_case_reviews; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_case_reviews (
    id bigint NOT NULL,
    case_id bigint NOT NULL,
    decision smallint NOT NULL,
    note text,
    reviewer_id bigint NOT NULL,
    conclusion jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_case_reviews_decision_check CHECK ((decision = ANY (ARRAY[1, 2])))
);


--
-- Name: TABLE seller_case_reviews; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_case_reviews IS '认定程序超管复核记录（含结论快照）';


--
-- Name: seller_cases; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_cases (
    id bigint NOT NULL,
    listing_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    kind smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    period_from timestamp with time zone NOT NULL,
    period_to timestamp with time zone NOT NULL,
    summary text NOT NULL,
    evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    pause_ref jsonb,
    opened_by bigint NOT NULL,
    opened_at timestamp with time zone NOT NULL,
    disclosed_by bigint,
    disclosed_at timestamp with time zone,
    appeal_deadline timestamp with time zone,
    appeal_text text,
    appeal_file_keys text[] DEFAULT '{}'::text[] NOT NULL,
    appeal_retest boolean DEFAULT false NOT NULL,
    appealed_at timestamp with time zone,
    retest_result text,
    retest_note text,
    retest_file_keys text[] DEFAULT '{}'::text[] NOT NULL,
    retest_performed_at timestamp with time zone,
    retest_by bigint,
    retest_at timestamp with time zone,
    result smallint,
    basis text,
    concluded_from timestamp with time zone,
    concluded_to timestamp with time zone,
    concluded_by bigint,
    concluded_at timestamp with time zone,
    pre_conclude_status smallint,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    closed_at timestamp with time zone,
    outcome jsonb,
    cancel_reason text,
    cancelled_by bigint,
    cancelled_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_cases_check CHECK ((period_from < period_to)),
    CONSTRAINT seller_cases_check1 CHECK (((concluded_from IS NULL) OR ((concluded_from >= period_from) AND (concluded_to <= period_to) AND (concluded_from < concluded_to)))),
    CONSTRAINT seller_cases_kind_check CHECK ((kind = ANY (ARRAY[1, 2, 3, 4, 5, 6, 9]))),
    CONSTRAINT seller_cases_pre_conclude_status_check CHECK ((pre_conclude_status = ANY (ARRAY[2, 3]))),
    CONSTRAINT seller_cases_result_check CHECK ((result = ANY (ARRAY[1, 2]))),
    CONSTRAINT seller_cases_retest_result_check CHECK ((retest_result = ANY (ARRAY['confirmed'::text, 'not_confirmed'::text, 'inconclusive'::text]))),
    CONSTRAINT seller_cases_status_check CHECK (((status >= 1) AND (status <= 6)))
);


--
-- Name: TABLE seller_cases; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_cases IS '02 12.1 卖家质量违约认定程序（《方案-认定程序》）';


--
-- Name: seller_grade_history; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_grade_history (
    seller_id bigint NOT NULL,
    grade_day date NOT NULL,
    grade smallint NOT NULL,
    is_new boolean DEFAULT false NOT NULL,
    metrics jsonb DEFAULT '{}'::jsonb NOT NULL,
    computed_at timestamp with time zone NOT NULL,
    formula_grade smallint,
    override_id bigint,
    CONSTRAINT seller_grade_history_grade_check CHECK (((grade >= 1) AND (grade <= 4)))
);


--
-- Name: seller_grade_overrides; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_grade_overrides (
    id bigint NOT NULL,
    override_no text NOT NULL,
    seller_id bigint NOT NULL,
    from_grade smallint NOT NULL,
    target_grade smallint NOT NULL,
    days smallint NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    requested_by bigint NOT NULL,
    approver_id bigint,
    approve_note text,
    approved_at timestamp with time zone,
    expires_at timestamp with time zone,
    ended_at timestamp with time zone,
    end_reason text,
    end_note text,
    ended_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_grade_overrides_check1 CHECK (((status <> 2) OR ((approver_id IS NOT NULL) AND (approved_at IS NOT NULL) AND (expires_at IS NOT NULL)))),
    CONSTRAINT seller_grade_overrides_check2 CHECK (((status <> ALL (ARRAY[4, 5])) OR ((ended_at IS NOT NULL) AND (end_reason IS NOT NULL)))),
    CONSTRAINT seller_grade_overrides_days_check CHECK (((days >= 1) AND (days <= 30))),
    CONSTRAINT seller_grade_overrides_end_reason_check CHECK ((end_reason = ANY (ARRAY['expired'::text, 'revoked'::text, 'hard_rule'::text, 'canceled'::text, 'lapsed'::text]))),
    CONSTRAINT seller_grade_overrides_from_grade_check CHECK (((from_grade >= 1) AND (from_grade <= 4))),
    CONSTRAINT seller_grade_overrides_status_check CHECK (((status >= 1) AND (status <= 5))),
    CONSTRAINT seller_grade_overrides_target_grade_check CHECK (((target_grade >= 1) AND (target_grade <= 3)))
);


--
-- Name: TABLE seller_grade_overrides; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_grade_overrides IS '卖家等级人工临时调整（D45）：超管审批，到期回到公式结果，硬规则（暂停、违规观察）不能被调高';


--
-- Name: seller_grade_runs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_grade_runs (
    grade_day date NOT NULL,
    sellers integer NOT NULL,
    changed integer NOT NULL,
    finished_at timestamp with time zone NOT NULL
);


--
-- Name: TABLE seller_grade_runs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_grade_runs IS '卖家等级每日全量重算记录（D45）：每日任务据此判断今天算过没有';


--
-- Name: seller_grades; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_grades (
    seller_id bigint NOT NULL,
    grade smallint NOT NULL,
    is_new boolean DEFAULT false NOT NULL,
    prev_grade smallint,
    grade_day date NOT NULL,
    metrics jsonb DEFAULT '{}'::jsonb NOT NULL,
    computed_at timestamp with time zone NOT NULL,
    changed_at timestamp with time zone NOT NULL,
    formula_grade smallint,
    override_id bigint,
    CONSTRAINT seller_grades_grade_check CHECK (((grade >= 1) AND (grade <= 4))),
    CONSTRAINT seller_grades_metrics_check CHECK ((jsonb_typeof(metrics) = 'object'::text)),
    CONSTRAINT seller_grades_prev_grade_check CHECK (((prev_grade >= 1) AND (prev_grade <= 4)))
);


--
-- Name: TABLE seller_grades; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_grades IS '卖家等级（D39）：每日重算，规则见系统设置 seller_grade_rules';


--
-- Name: seller_invoice_checks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_invoice_checks (
    id bigint NOT NULL,
    invoice_id bigint NOT NULL,
    provider text NOT NULL,
    outcome smallint NOT NULL,
    reasons jsonb NOT NULL,
    query jsonb NOT NULL,
    result jsonb NOT NULL,
    actor_id bigint,
    created_at timestamp with time zone NOT NULL,
    CONSTRAINT seller_invoice_checks_outcome_check CHECK (((outcome >= 1) AND (outcome <= 7)))
);


--
-- Name: TABLE seller_invoice_checks; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_invoice_checks IS 'D56 Z12 结算发票查验记录（复用采购的 invoicecheck 适配器）';


--
-- Name: seller_invoices; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_invoices (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    settlement_request_id bigint,
    invoice_no text,
    amount bigint NOT NULL,
    file_key text NOT NULL,
    verified_by bigint,
    verified_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    invoice_date date,
    returned_at timestamp with time zone,
    return_reason text,
    file_keys text[] DEFAULT '{}'::text[] NOT NULL,
    tax_amount bigint,
    verify_outcome smallint,
    verify_note text,
    verify_provider text,
    checked_at timestamp with time zone,
    auto_rule text,
    manual_checked_by bigint,
    manual_check_note text,
    recheck_requested_at timestamp with time zone,
    recheck_reason text
);


--
-- Name: COLUMN seller_invoices.file_keys; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN seller_invoices.file_keys IS '发票文件对象键（1–3 个，第一个同 file_key）';


--
-- Name: COLUMN seller_invoices.tax_amount; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN seller_invoices.tax_amount IS 'T-S15 税额（微元）；amount 是价税合计。为空 = 上线前上传的老发票';


--
-- Name: COLUMN seller_invoices.verify_outcome; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN seller_invoices.verify_outcome IS 'D56 Z12 发票查验结论（同 invoice_checks.outcome：1 一致 2 不符 3 作废 4 红冲 5 查无此票 6 服务不可用 7 需人工核对）；为空 = 没查';


--
-- Name: COLUMN seller_invoices.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN seller_invoices.auto_rule IS 'D56 Z12 系统按查验结论自动过发票关或自动退回用的规则；为空 = 人工';


--
-- Name: seller_ledgers; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_ledgers (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    account smallint NOT NULL,
    type smallint NOT NULL,
    amount bigint NOT NULL,
    balance_after bigint NOT NULL,
    ref_type smallint NOT NULL,
    ref_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_ledgers_account_check CHECK (((account >= 1) AND (account <= 7))),
    CONSTRAINT seller_ledgers_type_check CHECK (((type >= 1) AND (type <= 11)))
);


--
-- Name: seller_profile_change_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_profile_change_requests (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    before jsonb NOT NULL,
    changes jsonb NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    requested_by bigint NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_opinion text,
    CONSTRAINT seller_profile_change_requests_check1 CHECK (((status = 1) = (reviewed_by IS NULL))),
    CONSTRAINT seller_profile_change_requests_reason_check CHECK ((length(reason) > 0)),
    CONSTRAINT seller_profile_change_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: seller_profiles; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_profiles (
    user_id bigint NOT NULL,
    status smallint DEFAULT 0 NOT NULL,
    is_self_operated boolean DEFAULT false NOT NULL,
    hold_days smallint DEFAULT 8 NOT NULL,
    deposit_required bigint DEFAULT 0 NOT NULL,
    listing_limit integer DEFAULT 5 NOT NULL,
    auto_approve boolean,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_profiles_deposit_required_check CHECK ((deposit_required >= 0)),
    CONSTRAINT seller_profiles_hold_days_check CHECK ((hold_days >= 8)),
    CONSTRAINT seller_profiles_listing_limit_check CHECK ((listing_limit >= 0)),
    CONSTRAINT seller_profiles_status_check CHECK (((status >= 0) AND (status <= 6)))
);


--
-- Name: seller_settle_prefs; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE seller_settle_prefs (
    seller_id bigint NOT NULL,
    after_lock smallint NOT NULL,
    payout_account_id bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT seller_settle_prefs_after_lock_check CHECK ((after_lock = ANY (ARRAY[0, 1, 2])))
);


--
-- Name: TABLE seller_settle_prefs; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE seller_settle_prefs IS 'D56 Z11 卖家记住的「锁定后」偏好（确认对账单弹窗里选）';


--
-- Name: sensitive_pi_consents; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE sensitive_pi_consents (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    scene smallint NOT NULL,
    version text NOT NULL,
    withdrawn boolean DEFAULT false NOT NULL,
    consented_at timestamp with time zone DEFAULT now() NOT NULL,
    ip inet,
    user_agent text,
    CONSTRAINT sensitive_pi_consents_scene_check CHECK ((scene = ANY (ARRAY[1, 2]))),
    CONSTRAINT sensitive_pi_consents_version_check CHECK (((length(version) >= 1) AND (length(version) <= 32)))
);


--
-- Name: TABLE sensitive_pi_consents; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE sensitive_pi_consents IS '00 D71（8）敏感个人信息单独同意（个人信息保护法第 28、29 条）：实名页、收款账户页提交前弹窗同意的记录，只追加';


--
-- Name: service_fee_rules; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE service_fee_rules (
    id bigint NOT NULL,
    scope smallint NOT NULL,
    scope_id bigint DEFAULT 0 NOT NULL,
    rate_ppm integer NOT NULL,
    min_rate_ppm integer DEFAULT 0 NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    effective_to timestamp with time zone,
    status smallint DEFAULT 1 NOT NULL,
    created_by bigint,
    reviewed_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    review_opinion text,
    reviewed_at timestamp with time zone,
    note text,
    CONSTRAINT service_fee_rules_check CHECK (((scope = 1) = (scope_id = 0))),
    CONSTRAINT service_fee_rules_check1 CHECK (((effective_to IS NULL) OR (effective_to > effective_from))),
    CONSTRAINT service_fee_rules_min_rate_ppm_check CHECK (((min_rate_ppm >= 0) AND (min_rate_ppm <= 1000000))),
    CONSTRAINT service_fee_rules_rate_ppm_check CHECK (((rate_ppm >= 0) AND (rate_ppm <= 1000000))),
    CONSTRAINT service_fee_rules_scope_check CHECK ((scope = ANY (ARRAY[1, 2]))),
    CONSTRAINT service_fee_rules_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: setting_change_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE setting_change_requests (
    id bigint NOT NULL,
    key text NOT NULL,
    old_value jsonb NOT NULL,
    new_value jsonb NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    requested_by bigint NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_by bigint,
    reviewed_at timestamp with time zone,
    review_opinion text,
    CONSTRAINT setting_change_requests_check1 CHECK (((status = 1) = (reviewed_by IS NULL))),
    CONSTRAINT setting_change_requests_reason_check CHECK ((length(reason) > 0)),
    CONSTRAINT setting_change_requests_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: settlement_entries; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE settlement_entries (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    type smallint NOT NULL,
    usage_record_id bigint,
    buyer_id bigint,
    gross_amount bigint NOT NULL,
    platform_fee bigint NOT NULL,
    seller_income bigint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    hold_flags smallint DEFAULT 0 NOT NULL,
    release_at timestamp with time zone,
    reverses_entry_id bigint,
    reversal_seq integer,
    reversal_reason smallint,
    statement_id bigint,
    posted_batch_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    settle_at timestamp with time zone,
    released_at timestamp with time zone,
    released_amount bigint DEFAULT 0 NOT NULL,
    CONSTRAINT settlement_entries_check CHECK (((type <> ALL (ARRAY[1, 2])) OR (usage_record_id IS NOT NULL))),
    CONSTRAINT settlement_entries_check1 CHECK (((type <> ALL (ARRAY[1, 2, 3])) OR (gross_amount = (platform_fee + seller_income)))),
    CONSTRAINT settlement_entries_check2 CHECK (((type <> 3) OR ((reverses_entry_id IS NOT NULL) AND (reversal_seq IS NOT NULL) AND (reversal_reason IS NOT NULL) AND (gross_amount <= 0)))),
    CONSTRAINT settlement_entries_check3 CHECK (((type <> 2) OR (platform_fee = 0))),
    CONSTRAINT settlement_entries_hold_flags_check CHECK ((hold_flags >= 0)),
    CONSTRAINT settlement_entries_status_check CHECK (((status >= 1) AND (status <= 4))),
    CONSTRAINT settlement_entries_type_check CHECK (((type >= 1) AND (type <= 6)))
);


--
-- Name: settlement_entry_actions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE settlement_entry_actions (
    id bigint NOT NULL,
    entry_id bigint NOT NULL,
    action smallint NOT NULL,
    flag smallint DEFAULT 0 NOT NULL,
    reason text NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    applicant_id bigint NOT NULL,
    reviewer_id bigint,
    review_note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT settlement_entry_actions_action_check CHECK ((action = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT settlement_entry_actions_check1 CHECK (((action = 3) OR (flag <> 0))),
    CONSTRAINT settlement_entry_actions_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: settlement_requests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE settlement_requests (
    id bigint NOT NULL,
    request_no text NOT NULL,
    seller_id bigint NOT NULL,
    statement_ids bigint[] NOT NULL,
    amount bigint NOT NULL,
    payout_account_snapshot jsonb NOT NULL,
    voucher_type smallint,
    invoice_id bigint,
    status smallint DEFAULT 1 NOT NULL,
    reviewer_id bigint,
    second_reviewer_id bigint,
    reject_reason text,
    voucher_key text,
    paid_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    bank_serial text,
    paid_on date,
    fail_reason text,
    review_note text,
    reviewed_at timestamp with time zone,
    second_reviewed_at timestamp with time zone,
    invoice_return_reason text,
    invoice_deadline timestamp with time zone,
    auto_rule text,
    auto_review_at timestamp with time zone,
    auto_review_note text,
    fail_count smallint DEFAULT 0 NOT NULL,
    failed_at timestamp with time zone,
    CONSTRAINT settlement_requests_amount_check CHECK (((amount > 0) AND ((amount % (10000)::bigint) = 0))),
    CONSTRAINT settlement_requests_statement_ids_check CHECK ((cardinality(statement_ids) > 0)),
    CONSTRAINT settlement_requests_status_check CHECK (((status >= 1) AND (status <= 7)))
);


--
-- Name: COLUMN settlement_requests.invoice_deadline; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN settlement_requests.invoice_deadline IS 'D56 Z12 待开票截止时间（被系统自动退回发票时至少顺延到退回后第 7 天）；为空 = 发起后 settle_invoice_timeout_days 天';


--
-- Name: COLUMN settlement_requests.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN settlement_requests.auto_rule IS 'D56 Z13 系统初审用的规则（自动通过到待付款）；为空 = 财务审核';


--
-- Name: COLUMN settlement_requests.auto_review_note; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN settlement_requests.auto_review_note IS 'D56 Z13 没有系统初审、留给财务的原因（逐条，中文）；或付款前新出现风险退回人工的原因';


--
-- Name: settlement_reversal_splits; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE settlement_reversal_splits (
    entry_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    from_pending bigint DEFAULT 0 NOT NULL,
    from_payable bigint DEFAULT 0 NOT NULL,
    from_deposit bigint DEFAULT 0 NOT NULL,
    to_debt bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT settlement_reversal_splits_from_deposit_check CHECK ((from_deposit >= 0)),
    CONSTRAINT settlement_reversal_splits_from_payable_check CHECK ((from_payable >= 0)),
    CONSTRAINT settlement_reversal_splits_from_pending_check CHECK ((from_pending >= 0)),
    CONSTRAINT settlement_reversal_splits_to_debt_check CHECK ((to_debt >= 0))
);


--
-- Name: staff; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE staff (
    id bigint NOT NULL,
    username text NOT NULL,
    password_hash text NOT NULL,
    totp_secret_enc bytea,
    totp_last_step bigint,
    role smallint NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    last_login_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    display_name text,
    must_change_password boolean DEFAULT false NOT NULL,
    totp_bound_at timestamp with time zone,
    password_changed_at timestamp with time zone,
    created_by bigint,
    credential_requested_by bigint,
    credential_requested_at timestamp with time zone,
    CONSTRAINT staff_role_check CHECK ((role = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: staff_identities; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE staff_identities (
    staff_id bigint NOT NULL,
    linked_user_id bigint,
    phone_hash text,
    phone_tail text,
    id_no_hash text,
    id_no_tail text,
    updated_by bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: staff_notifications; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE staff_notifications (
    id bigint NOT NULL,
    staff_id bigint NOT NULL,
    kind text NOT NULL,
    title text NOT NULL,
    body text DEFAULT ''::text NOT NULL,
    target text,
    dedupe_key text NOT NULL,
    read_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT staff_notifications_kind_check CHECK ((kind = ANY (ARRAY['new_todo'::text, 'overdue'::text, 'mismatch'::text, 'reviewed'::text, 'alert'::text, 'ops_alert'::text, 'upstream'::text])))
);


--
-- Name: TABLE staff_notifications; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE staff_notifications IS 'D54 T-O5 员工通知中心：新待办、超期、核对不平、你发起的单被复核、风控告警（D84，任务 report.staff_notify 生成）、运行告警（评审 R1，Alertmanager 经 api 转发时写入）、上游平台（评审 M2，平台自营与托管账号的上游通知同步给超管）';


--
-- Name: staff_todo_marks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE staff_todo_marks (
    staff_id bigint NOT NULL,
    todo_type text NOT NULL,
    count bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: statement_concentration_reviews; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE statement_concentration_reviews (
    id bigint NOT NULL,
    statement_id bigint NOT NULL,
    conclusion smallint NOT NULL,
    basis text NOT NULL,
    whitelist_buyer_id bigint,
    status smallint DEFAULT 1 NOT NULL,
    applicant_id bigint NOT NULL,
    reviewer_id bigint,
    review_note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT statement_concentration_reviews_conclusion_check CHECK ((conclusion = ANY (ARRAY[1, 2]))),
    CONSTRAINT statement_concentration_reviews_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: statement_late_disputes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE statement_late_disputes (
    id bigint NOT NULL,
    statement_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    note text NOT NULL,
    attachments text[] DEFAULT '{}'::text[] NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    resolution_note text,
    adjustment_id bigint,
    resolved_by bigint,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT statement_late_disputes_note_check CHECK (((char_length(note) >= 1) AND (char_length(note) <= 2000))),
    CONSTRAINT statement_late_disputes_status_check CHECK ((status = ANY (ARRAY[1, 2, 3])))
);


--
-- Name: TABLE statement_late_disputes; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE statement_late_disputes IS 'D59 Z09 视为确认后 5 个工作日内卖家提的异议：不改对账单状态（可能已锁定、已付款），财务核实后调账更正滚入下期或维持原单';


--
-- Name: statements; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE statements (
    id bigint NOT NULL,
    statement_no text NOT NULL,
    seller_id bigint NOT NULL,
    period_start date NOT NULL,
    period_end date NOT NULL,
    gross_total bigint DEFAULT 0 NOT NULL,
    platform_fee_total bigint DEFAULT 0 NOT NULL,
    reversal_total bigint DEFAULT 0 NOT NULL,
    probe_total bigint DEFAULT 0 NOT NULL,
    transferred_amount bigint DEFAULT 0 NOT NULL,
    adjustment_total bigint DEFAULT 0 NOT NULL,
    debt_offset bigint DEFAULT 0 NOT NULL,
    carry_in bigint DEFAULT 0 NOT NULL,
    payable_amount bigint DEFAULT 0 NOT NULL,
    rounding_carry bigint DEFAULT 0 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    paid_via smallint,
    seller_dispute_note text,
    confirmed_at timestamp with time zone,
    locked_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    reversal_external_total bigint DEFAULT 0 NOT NULL,
    deficit_to_debt bigint DEFAULT 0 NOT NULL,
    entry_count integer DEFAULT 0 NOT NULL,
    locked_at timestamp with time zone,
    lock_check jsonb,
    concentration_reviewed_at timestamp with time zone,
    finance_note text,
    replaced_by bigint,
    regenerate_reason text,
    ledger_payable_delta bigint DEFAULT 0 NOT NULL,
    seller_dispute_attachments text[] DEFAULT '{}'::text[] NOT NULL,
    after_lock smallint,
    after_lock_account bigint,
    after_lock_done_at timestamp with time zone,
    after_lock_note text,
    after_lock_tried_at timestamp with time zone,
    deemed_confirmed_at timestamp with time zone,
    confirm_clock_from timestamp with time zone,
    concentration_auto_at timestamp with time zone,
    CONSTRAINT statements_check CHECK ((period_end >= period_start)),
    CONSTRAINT statements_deficit_to_debt_check CHECK ((deficit_to_debt >= 0)),
    CONSTRAINT statements_payable_amount_check CHECK (((payable_amount >= 0) AND ((payable_amount % (10000)::bigint) = 0))),
    CONSTRAINT statements_rounding_carry_check CHECK (((rounding_carry >= 0) AND (rounding_carry < 10000))),
    CONSTRAINT statements_status_check CHECK (((status >= 1) AND (status <= 6)))
);


--
-- Name: COLUMN statements.seller_dispute_attachments; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.seller_dispute_attachments IS '卖家提异议时上传的附件对象键（0–3 个）';


--
-- Name: COLUMN statements.after_lock; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.after_lock IS 'D56 Z11 卖家确认时选的锁定后动作：0 不自动 1 自动转入余额 2 自动申请结算；为空 = 老数据 / 没选';


--
-- Name: COLUMN statements.after_lock_note; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.after_lock_note IS 'D56 Z11 系统执行锁定后动作的结果或还在等什么（如不足最低结算金额、收款账户冷却中）';


--
-- Name: COLUMN statements.after_lock_tried_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.after_lock_tried_at IS 'A218 Z11 系统上次尝试锁定后动作的时间（每轮按它轮转，为空 = 还没试过）';


--
-- Name: COLUMN statements.deemed_confirmed_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.deemed_confirmed_at IS 'D59 Z09 卖家逾期未确认也未提异议，系统按《卖家服务协议》视为确认的时间；为空 = 卖家自己确认或还没确认';


--
-- Name: COLUMN statements.confirm_clock_from; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.confirm_clock_from IS 'D59 Z09 视为确认的起算点（财务维持原单、退回待确认时重新起算）；为空 = 按出单时间';


--
-- Name: COLUMN statements.concentration_auto_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN statements.concentration_auto_at IS 'D59 Z15 锁定前集中度命中、由系统引用 30 天内人工放行结论自动放行的时间';


--
-- Name: status_incident_updates; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE status_incident_updates (
    id bigint NOT NULL,
    incident_id bigint NOT NULL,
    body text NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT status_incident_updates_body_check CHECK (((char_length(body) >= 1) AND (char_length(body) <= 1000)))
);


--
-- Name: TABLE status_incident_updates; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE status_incident_updates IS '00 A390 事故进展更新（只追加）';


--
-- Name: status_incidents; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE status_incidents (
    id bigint NOT NULL,
    title text NOT NULL,
    impact text NOT NULL,
    models text[] DEFAULT '{}'::text[] NOT NULL,
    body text DEFAULT ''::text NOT NULL,
    started_at timestamp with time zone NOT NULL,
    resolved_at timestamp with time zone,
    hidden boolean DEFAULT false NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT status_incidents_check CHECK (((resolved_at IS NULL) OR (resolved_at >= started_at))),
    CONSTRAINT status_incidents_impact_check CHECK ((impact = ANY (ARRAY['minor'::text, 'major'::text, 'outage'::text]))),
    CONSTRAINT status_incidents_title_check CHECK (((char_length(title) >= 1) AND (char_length(title) <= 100)))
);


--
-- Name: TABLE status_incidents; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE status_incidents IS '00 A390 状态页事故公告（运营发布；resolved_at 为空 = 进行中）';


--
-- Name: supplier_app_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE supplier_app_events (
    id bigint NOT NULL,
    app_id bigint NOT NULL,
    action text NOT NULL,
    from_status smallint,
    to_status smallint,
    actor_type smallint NOT NULL,
    actor_id bigint,
    note text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: supplier_applications; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE supplier_applications (
    id bigint NOT NULL,
    app_no text NOT NULL,
    user_id bigint NOT NULL,
    kind smallint NOT NULL,
    status smallint NOT NULL,
    supplier_type smallint DEFAULT 3 NOT NULL,
    intro text DEFAULT ''::text NOT NULL,
    lines jsonb DEFAULT '[]'::jsonb NOT NULL,
    payment_terms jsonb DEFAULT '[]'::jsonb NOT NULL,
    tax_rate_ppm integer,
    qual_files jsonb DEFAULT '[]'::jsonb NOT NULL,
    contacts jsonb DEFAULT '[]'::jsonb NOT NULL,
    company_name text,
    uscc_tail text,
    submitted_at timestamp with time zone,
    initial_by bigint,
    initial_at timestamp with time zone,
    initial_note text,
    review_by bigint,
    review_at timestamp with time zone,
    review_note text,
    return_reason text,
    reject_reason text,
    return_count integer DEFAULT 0 NOT NULL,
    profile_version integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    auto_rule text,
    CONSTRAINT supplier_applications_kind_check CHECK ((kind = ANY (ARRAY[1, 2]))),
    CONSTRAINT supplier_applications_status_check CHECK (((status >= 1) AND (status <= 7))),
    CONSTRAINT supplier_applications_supplier_type_check CHECK (((supplier_type >= 1) AND (supplier_type <= 3))),
    CONSTRAINT supplier_applications_tax_rate_ppm_check CHECK (((tax_rate_ppm IS NULL) OR ((tax_rate_ppm >= 0) AND (tax_rate_ppm <= 1000000))))
);


--
-- Name: TABLE supplier_applications; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE supplier_applications IS '平台供应商入驻 / 资料变更申请（D47）：运营初审 → 财务复核，通过后写 supplier_profiles';


--
-- Name: COLUMN supplier_applications.auto_rule; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN supplier_applications.auto_rule IS 'D57 Z28 只改联系人的资料变更由系统直接生效用的规则（为空 = 人工审核）';


--
-- Name: supplier_platforms; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE supplier_platforms (
    id bigint NOT NULL,
    seller_id bigint NOT NULL,
    name text NOT NULL,
    base_url text NOT NULL,
    base_host text NOT NULL,
    base_port integer DEFAULT 443 NOT NULL,
    platform_type smallint DEFAULT 3 NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    proxy_scheme smallint,
    proxy_host text,
    proxy_port integer,
    proxy_user_set boolean DEFAULT false NOT NULL,
    recharge_fx_ppm bigint NOT NULL,
    bill_currency text DEFAULT 'USD'::text NOT NULL,
    markup_ppm bigint NOT NULL,
    sync_consent_at timestamp with time zone,
    sync_mode smallint DEFAULT 0 NOT NULL,
    pause_on_loss boolean DEFAULT false NOT NULL,
    sync_caps smallint DEFAULT 0 NOT NULL,
    caps_checked_at timestamp with time zone,
    balance_key_asset_id bigint,
    balance_nano bigint,
    balance_checked_at timestamp with time zone,
    balance_alert_nano bigint,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT supplier_platforms_balance_alert_nano_check CHECK (((balance_alert_nano IS NULL) OR (balance_alert_nano >= 0))),
    CONSTRAINT supplier_platforms_base_host_check CHECK ((base_host = lower(base_host))),
    CONSTRAINT supplier_platforms_base_url_check CHECK ((base_url ~ '^https?://[^/]+'::text)),
    CONSTRAINT supplier_platforms_bill_currency_check CHECK ((bill_currency = 'USD'::text)),
    CONSTRAINT supplier_platforms_check CHECK (((sync_mode = 0) OR (sync_consent_at IS NOT NULL))),
    CONSTRAINT supplier_platforms_markup_ppm_check CHECK (((markup_ppm >= 0) AND (markup_ppm <= 10000000))),
    CONSTRAINT supplier_platforms_name_check CHECK (((char_length(name) >= 2) AND (char_length(name) <= 30))),
    CONSTRAINT supplier_platforms_platform_type_check CHECK ((platform_type = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT supplier_platforms_recharge_fx_ppm_check CHECK (((recharge_fx_ppm > 0) AND (recharge_fx_ppm <= 100000000))),
    CONSTRAINT supplier_platforms_status_check CHECK ((status = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT supplier_platforms_sync_caps_check CHECK (((sync_caps >= 0) AND (sync_caps <= 3))),
    CONSTRAINT supplier_platforms_sync_mode_check CHECK ((sync_mode = ANY (ARRAY[0, 1, 2])))
);


--
-- Name: TABLE supplier_platforms; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE supplier_platforms IS 'D82 上游平台：只存卖家填写与算出的数字，不存上游原文、登录令牌、代理密文';


--
-- Name: supplier_profiles; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE supplier_profiles (
    user_id bigint NOT NULL,
    app_id bigint NOT NULL,
    version integer NOT NULL,
    supplier_type smallint NOT NULL,
    intro text NOT NULL,
    lines jsonb NOT NULL,
    payment_terms jsonb NOT NULL,
    tax_rate_ppm integer NOT NULL,
    qual_files jsonb NOT NULL,
    contacts jsonb NOT NULL,
    company_name text NOT NULL,
    uscc_tail text,
    approved_by bigint NOT NULL,
    approved_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE supplier_profiles; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE supplier_profiles IS '平台供应商档案（D47）：最近一次审核通过的申请内容，生成采购单草稿时用';


--
-- Name: system_settings; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE system_settings (
    key text NOT NULL,
    value jsonb NOT NULL,
    description text,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    default_value jsonb
);


--
-- Name: trial_credit_grants; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE trial_credit_grants (
    user_id bigint NOT NULL,
    amount bigint NOT NULL,
    skip_reason text,
    device_hash text,
    ip_hash text,
    created_at timestamp with time zone NOT NULL,
    CONSTRAINT trial_credit_grants_amount_check CHECK ((amount >= 0)),
    CONSTRAINT trial_credit_grants_check CHECK (((amount > 0) = (skip_reason IS NULL)))
);


--
-- Name: TABLE trial_credit_grants; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE trial_credit_grants IS 'D67 新用户体验额度发放记录（注册事务内写，每个新账号一行，发了或没发都记）';


--
-- Name: trust_appeal_events; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE trust_appeal_events (
    id bigint NOT NULL,
    appeal_id bigint NOT NULL,
    action text NOT NULL,
    actor_type smallint NOT NULL,
    actor_id bigint,
    note text,
    data jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT trust_appeal_events_action_check CHECK ((action = ANY (ARRAY['submit'::text, 'accept'::text, 'propose'::text, 'return'::text, 'conclude'::text, 'withdraw'::text, 'recompute'::text]))),
    CONSTRAINT trust_appeal_events_data_check CHECK ((jsonb_typeof(data) = 'object'::text))
);


--
-- Name: TABLE trust_appeal_events; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE trust_appeal_events IS '申诉处理时间线（D45）';


--
-- Name: trust_appeals; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE trust_appeals (
    id bigint NOT NULL,
    appeal_no text NOT NULL,
    seller_id bigint NOT NULL,
    listing_id bigint,
    target text NOT NULL,
    statement text NOT NULL,
    evidence_keys text[] DEFAULT '{}'::text[] NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    decision_basis text,
    public_note text,
    exclude_until timestamp with time zone,
    arbiter_id bigint,
    decided_at timestamp with time zone,
    reply_deadline timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    handler_id bigint,
    handled_at timestamp with time zone,
    proposal jsonb,
    proposer_id bigint,
    proposed_at timestamp with time zone,
    review_note text,
    exclude_from timestamp with time zone,
    exclude_to timestamp with time zone,
    exclude_criteria text[],
    recomputed_at timestamp with time zone,
    auto_accepted boolean,
    system_draft jsonb,
    CONSTRAINT trust_appeals_check1 CHECK (((status = 2) OR (exclude_until IS NULL))),
    CONSTRAINT trust_appeals_check2 CHECK (((target <> 'grade'::text) OR (listing_id IS NULL))),
    CONSTRAINT trust_appeals_target_check CHECK ((target = ANY (ARRAY['authenticity'::text, 'metering'::text, 'stability'::text, 'capacity'::text, 'overhead'::text, 'dispute'::text, 'grade'::text])))
);


--
-- Name: COLUMN trust_appeals.auto_accepted; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN trust_appeals.auto_accepted IS 'D50 Z24 提交即由系统受理（为空或 false = 人工受理或未受理）';


--
-- Name: COLUMN trust_appeals.system_draft; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN trust_appeals.system_draft IS 'D50 Z24 系统预填的结论草案：{rule, version, proposal, basis}；只是草案，初审与复核仍由两个人做';


--
-- Name: upstream_cost_changes; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE upstream_cost_changes (
    id bigint NOT NULL,
    asset_id bigint NOT NULL,
    platform_id bigint,
    seller_id bigint NOT NULL,
    source smallint NOT NULL,
    old_mult_ppm bigint,
    old_peak_ppm bigint,
    new_mult_ppm bigint NOT NULL,
    new_peak_ppm bigint NOT NULL,
    anomaly boolean DEFAULT false NOT NULL,
    anomaly_ack_at timestamp with time zone,
    suggestions jsonb DEFAULT '[]'::jsonb NOT NULL,
    results jsonb DEFAULT '[]'::jsonb NOT NULL,
    outcome smallint DEFAULT 1 NOT NULL,
    follow_due_at timestamp with time zone,
    detected_at timestamp with time zone NOT NULL,
    confirmed_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT upstream_cost_changes_outcome_check CHECK (((outcome >= 1) AND (outcome <= 6))),
    CONSTRAINT upstream_cost_changes_source_check CHECK ((source = ANY (ARRAY[1, 2, 3, 4])))
);


--
-- Name: usage_daily; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_daily (
    day date NOT NULL,
    user_id bigint NOT NULL,
    api_key_id bigint DEFAULT 0 NOT NULL,
    listing_id bigint DEFAULT 0 NOT NULL,
    seller_id bigint DEFAULT 0 NOT NULL,
    model_code text NOT NULL,
    req_n integer DEFAULT 0 NOT NULL,
    success_n integer DEFAULT 0 NOT NULL,
    in_tokens bigint DEFAULT 0 NOT NULL,
    out_tokens bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cache_write_tokens bigint DEFAULT 0 NOT NULL,
    buyer_cost bigint DEFAULT 0 NOT NULL,
    platform_fee bigint DEFAULT 0 NOT NULL,
    seller_income bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    duration_ms_sum bigint DEFAULT 0 NOT NULL,
    duration_n integer DEFAULT 0 NOT NULL,
    ttft_ms_sum bigint DEFAULT 0 NOT NULL,
    ttft_n integer DEFAULT 0 NOT NULL,
    estimated_n integer DEFAULT 0 NOT NULL,
    platform_billed_n integer DEFAULT 0 NOT NULL,
    ref_cost bigint DEFAULT 0 NOT NULL,
    ref_base bigint DEFAULT 0 NOT NULL
);


--
-- Name: COLUMN usage_daily.ref_cost; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_daily.ref_cost IS '00 D72：同 usage_hourly.ref_cost';


--
-- Name: COLUMN usage_daily.ref_base; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_daily.ref_base IS '00 D72：同 usage_hourly.ref_base';


--
-- Name: usage_events_raw; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_events_raw (
    id bigint NOT NULL,
    source smallint NOT NULL,
    litellm_call_id text,
    payload jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    processed_at timestamp with time zone,
    error text,
    next_check_at timestamp with time zone
);


--
-- Name: usage_hourly; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_hourly (
    bucket_start timestamp with time zone NOT NULL,
    user_id bigint NOT NULL,
    api_key_id bigint DEFAULT 0 NOT NULL,
    listing_id bigint DEFAULT 0 NOT NULL,
    seller_id bigint DEFAULT 0 NOT NULL,
    model_code text NOT NULL,
    req_n integer DEFAULT 0 NOT NULL,
    success_n integer DEFAULT 0 NOT NULL,
    in_tokens bigint DEFAULT 0 NOT NULL,
    out_tokens bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cache_write_tokens bigint DEFAULT 0 NOT NULL,
    buyer_cost bigint DEFAULT 0 NOT NULL,
    platform_fee bigint DEFAULT 0 NOT NULL,
    seller_income bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    duration_ms_sum bigint DEFAULT 0 NOT NULL,
    duration_n integer DEFAULT 0 NOT NULL,
    ttft_ms_sum bigint DEFAULT 0 NOT NULL,
    ttft_n integer DEFAULT 0 NOT NULL,
    estimated_n integer DEFAULT 0 NOT NULL,
    platform_billed_n integer DEFAULT 0 NOT NULL,
    ref_cost bigint DEFAULT 0 NOT NULL,
    ref_base bigint DEFAULT 0 NOT NULL
);


--
-- Name: COLUMN usage_hourly.ref_cost; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_hourly.ref_cost IS '00 D72：计费成功且有官方参考价的调用，按官方参考价估算的同量成本（微元）';


--
-- Name: COLUMN usage_hourly.ref_base; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_hourly.ref_base IS '00 D72：与 ref_cost 同一批调用的买家实付（微元）';


--
-- Name: usage_ingest_keys; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_ingest_keys (
    litellm_call_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: usage_pending; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_pending (
    call_id text NOT NULL,
    user_id bigint NOT NULL,
    meter jsonb NOT NULL,
    deadline timestamp with time zone NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: usage_records; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE usage_records (
    id bigint NOT NULL,
    litellm_call_id text NOT NULL,
    engine_request_id text,
    user_id bigint NOT NULL,
    api_key_id bigint,
    seller_id bigint,
    asset_id bigint,
    listing_id bigint,
    model_code text NOT NULL,
    price_id bigint,
    fee_rate_ppm integer DEFAULT 0 NOT NULL,
    in_tokens bigint DEFAULT 0 NOT NULL,
    out_tokens bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cache_write_tokens bigint DEFAULT 0 NOT NULL,
    usage_source smallint NOT NULL,
    upstream_in_tokens bigint,
    upstream_out_tokens bigint,
    meter_in bigint,
    meter_out bigint,
    count_method smallint,
    count_skipped boolean DEFAULT false NOT NULL,
    meter_state smallint,
    call_type smallint NOT NULL,
    source_tag smallint,
    buyer_cost bigint DEFAULT 0 NOT NULL,
    paid_by_cash_refundable bigint DEFAULT 0 NOT NULL,
    paid_by_cash_transferred bigint DEFAULT 0 NOT NULL,
    paid_by_gift bigint DEFAULT 0 NOT NULL,
    platform_fee bigint DEFAULT 0 NOT NULL,
    seller_income bigint DEFAULT 0 NOT NULL,
    engine_cost bigint,
    billing_state smallint NOT NULL,
    client_disconnected boolean DEFAULT false NOT NULL,
    attempts jsonb,
    status_code smallint,
    is_stream boolean DEFAULT false NOT NULL,
    duration_ms integer,
    ttft_ms integer,
    request_time timestamp with time zone NOT NULL,
    ended_at timestamp with time zone,
    source smallint NOT NULL,
    client_ip inet,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    route_mode smallint,
    error_code text,
    base_request_id text,
    overhead_tokens bigint DEFAULT 0 NOT NULL,
    overhead_bearer smallint,
    upstream_cache_read_tokens bigint,
    upstream_cache_write_tokens bigint,
    in_uncalibrated boolean DEFAULT false NOT NULL,
    out_uncalibrated boolean DEFAULT false NOT NULL,
    listing_attribution smallint,
    attributed_listing_ids bigint[],
    po_item_id bigint,
    po_cost bigint,
    meter_cmp_in bigint,
    meter_cmp_out bigint,
    client_request_id text,
    usage_tag text,
    project_id bigint,
    CONSTRAINT usage_records_check CHECK ((buyer_cost = ((paid_by_cash_refundable + paid_by_cash_transferred) + paid_by_gift)))
)
PARTITION BY RANGE (request_time);


--
-- Name: COLUMN usage_records.usage_source; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.usage_source IS 'enum.Usage*：1 upstream 上游 2 estimated 引擎估算 3 platform 平台计数改判 4 platform_estimated 平台估算（网关、回调、SpendLogs 都没有 usage）';


--
-- Name: COLUMN usage_records.source; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.source IS 'enum.RecordFrom*：1 gateway 网关计量（默认，权威） 2 callback 回调补录 3 reconcile 对账补录';


--
-- Name: COLUMN usage_records.overhead_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.overhead_tokens IS 'adj = min(快照附加量, max(0, 上游输入总量 − 平台计数))；seller 已从 in/cache_* 中按单价从贵到便宜扣除，buyer 含在其中；探针一律扣除';


--
-- Name: COLUMN usage_records.overhead_bearer; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.overhead_bearer IS '计费时采用的承担方式（enum.Overhead*）；NULL = 没有快照（旧行），探针记 1（已扣除）';


--
-- Name: COLUMN usage_records.upstream_cache_read_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.upstream_cache_read_tokens IS '上游上报的缓存读 token 原值（未扣附加量、未改判缩放）；NULL = 旧行或没有上游 usage';


--
-- Name: COLUMN usage_records.upstream_cache_write_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.upstream_cache_write_tokens IS '上游上报的缓存写 token 原值；NULL = 旧行或没有上游 usage';


--
-- Name: COLUMN usage_records.in_uncalibrated; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.in_uncalibrated IS '同 request_meters.in_uncalibrated（入账时抄过来）';


--
-- Name: COLUMN usage_records.out_uncalibrated; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.out_uncalibrated IS '同 request_meters.out_uncalibrated';


--
-- Name: COLUMN usage_records.listing_attribution; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.listing_attribution IS '失败归因来源（00 D22）：NULL 直接归因；1 引擎失败回调；2 首选挂牌兜底';


--
-- Name: COLUMN usage_records.attributed_listing_ids; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.attributed_listing_ids IS '这条失败计入了哪些挂牌的 listing_stats_5m（00 D22）；兜底归因时 listing_id 为空、只记在这里';


--
-- Name: COLUMN usage_records.po_item_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.po_item_id IS '平台采购挂牌的采购行（与 po_cost 同时非空）';


--
-- Name: COLUMN usage_records.po_cost; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.po_cost IS '采购成本 = 平台计费 token × 采购价（money.Cost），与买家扣费同一入账事务记入预付台账（方案 5.2、7.3）';


--
-- Name: COLUMN usage_records.meter_cmp_in; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.meter_cmp_in IS '交叉校验用的上游输入可比量（上游输入总量 − 附加量 adj，与 meter_in 同口径）；空 = 没做交叉校验（00 A389）';


--
-- Name: COLUMN usage_records.meter_cmp_out; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.meter_cmp_out IS '交叉校验用的上游输出可比量（推理不可见时去掉推理 token，与 meter_out 同口径）；空 = 没做交叉校验（00 A389）';


--
-- Name: COLUMN usage_records.client_request_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.client_request_id IS '买家自带的 X-Request-Id，抄自 request_meters（00 A390）';


--
-- Name: COLUMN usage_records.usage_tag; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.usage_tag IS '买家用量标签，抄自 request_meters（00 A390）';


--
-- Name: COLUMN usage_records.project_id; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN usage_records.project_id IS '请求时这把 Key 所属的项目，抄自 request_meters（00 A393）；NULL = 未分组';


--
-- Name: user_watchlists; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE user_watchlists (
    user_id bigint NOT NULL,
    model_codes text[] DEFAULT '{}'::text[] NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT user_watchlists_model_codes_check CHECK ((cardinality(model_codes) <= 200))
);


--
-- Name: TABLE user_watchlists; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON TABLE user_watchlists IS '00 A390 账号自选模型（登录后与本机合并）';


--
-- Name: users; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE users (
    id bigint NOT NULL,
    phone text NOT NULL,
    email text,
    password_hash text,
    status smallint DEFAULT 1 NOT NULL,
    kyc_type smallint DEFAULT 0 NOT NULL,
    kyc_verified_at timestamp with time zone,
    can_sell boolean DEFAULT false NOT NULL,
    sell_frozen_reason text,
    engine_synced_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    nickname text,
    last_login_at timestamp with time zone,
    password_changed_at timestamp with time zone,
    invited_by bigint,
    managed_by_platform boolean DEFAULT false NOT NULL,
    CONSTRAINT users_kyc_type_check CHECK ((kyc_type = ANY (ARRAY[0, 1, 2]))),
    CONSTRAINT users_nickname_check CHECK (((nickname IS NULL) OR ((char_length(nickname) >= 2) AND (char_length(nickname) <= 12))))
);


--
-- Name: COLUMN users.managed_by_platform; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN users.managed_by_platform IS '平台托管账号：只能由超管经管理端一次性交接码进入，不能短信或密码登录';


--
-- Name: verification_address_checks; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_address_checks (
    asset_id bigint NOT NULL,
    checked_at timestamp with time zone NOT NULL,
    resolved_ips text[] DEFAULT '{}'::text[] NOT NULL,
    result smallint NOT NULL,
    detail text,
    change_day date,
    changes_today integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT verification_address_checks_result_check CHECK (((result >= 1) AND (result <= 5)))
);


--
-- Name: verification_baselines; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_baselines (
    id bigint NOT NULL,
    model_code text NOT NULL,
    version text NOT NULL,
    tokenizer_samples jsonb DEFAULT '{}'::jsonb NOT NULL,
    meter_coef jsonb DEFAULT '{}'::jsonb NOT NULL,
    answer_profile jsonb DEFAULT '{}'::jsonb NOT NULL,
    perf_range jsonb DEFAULT '{}'::jsonb NOT NULL,
    collected_at timestamp with time zone DEFAULT now() NOT NULL,
    collected_by bigint
);


--
-- Name: verification_probe_calls; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_probe_calls (
    id bigint NOT NULL,
    call_id text NOT NULL,
    listing_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    report_id bigint,
    self_test_id bigint,
    purpose smallint NOT NULL,
    check_code text NOT NULL,
    via_engine boolean DEFAULT true NOT NULL,
    stream boolean DEFAULT false NOT NULL,
    status_code integer,
    success boolean NOT NULL,
    error_code text,
    response_id text,
    in_tokens bigint DEFAULT 0 NOT NULL,
    out_tokens bigint DEFAULT 0 NOT NULL,
    cache_read_tokens bigint DEFAULT 0 NOT NULL,
    cache_write_tokens bigint DEFAULT 0 NOT NULL,
    price_id bigint,
    cost_micros bigint DEFAULT 0 NOT NULL,
    engine_cost_micros bigint,
    settle boolean DEFAULT true NOT NULL,
    ttft_ms integer,
    duration_ms integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    overhead_tokens bigint DEFAULT 0 NOT NULL,
    overhead_observed bigint,
    CONSTRAINT verification_probe_calls_cost_micros_check CHECK ((cost_micros >= 0)),
    CONSTRAINT verification_probe_calls_purpose_check CHECK (((purpose >= 1) AND (purpose <= 6)))
);


--
-- Name: COLUMN verification_probe_calls.overhead_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_probe_calls.overhead_tokens IS '本次探针应扣除的附加量（in/cache_* 存上游原始值）；billing 入账时作为强制扣减量，只扣一次';


--
-- Name: COLUMN verification_probe_calls.overhead_observed; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_probe_calls.overhead_observed IS 'V17 与探活的附加量原始观测（上游输入总量 − 平台计数，不封顶，可为负）；其他检测项为 NULL';


--
-- Name: verification_questions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_questions (
    id bigint NOT NULL,
    set_version text NOT NULL,
    kind smallint NOT NULL,
    model_scope text[] DEFAULT '{}'::text[] NOT NULL,
    payload_enc bytea NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: verification_reports; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_reports (
    id bigint NOT NULL,
    listing_id bigint NOT NULL,
    asset_version_id bigint,
    trigger smallint NOT NULL,
    items jsonb DEFAULT '{}'::jsonb NOT NULL,
    verdict smallint,
    suspicion_score integer,
    question_set_version text,
    baseline_version text,
    evidence_key text,
    ttft_ms integer,
    tokens_per_sec integer,
    duration_ms integer,
    probe_calls integer DEFAULT 0 NOT NULL,
    cost_amount bigint DEFAULT 0 NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    state smallint DEFAULT 3 NOT NULL,
    scope smallint DEFAULT 1 NOT NULL,
    requested_by_type smallint DEFAULT 3 NOT NULL,
    requested_by bigint,
    retest_of bigint,
    gray_flag boolean DEFAULT false NOT NULL,
    error_code text,
    tokens_used bigint DEFAULT 0 NOT NULL,
    not_before timestamp with time zone DEFAULT now() NOT NULL,
    channel_at timestamp with time zone,
    lease_until timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    note text,
    decision smallint,
    decision_note text,
    decided_by bigint,
    decided_at timestamp with time zone,
    overhead_tokens bigint,
    overhead_min_tokens bigint,
    overhead_median_tokens bigint,
    overhead_cache_ppm integer,
    overhead_prompt_tokens bigint[],
    CONSTRAINT verification_reports_decision_check CHECK ((decision = ANY (ARRAY[2, 3]))),
    CONSTRAINT verification_reports_decision_chk CHECK (((decision IS NULL) OR ((decision_note IS NOT NULL) AND (decided_by IS NOT NULL)))),
    CONSTRAINT verification_reports_overhead_cache_ppm_check CHECK (((overhead_cache_ppm >= 0) AND (overhead_cache_ppm <= 1000000))),
    CONSTRAINT verification_reports_overhead_median_tokens_check CHECK ((overhead_median_tokens >= 0)),
    CONSTRAINT verification_reports_overhead_min_tokens_check CHECK ((overhead_min_tokens >= 0)),
    CONSTRAINT verification_reports_overhead_tokens_check CHECK ((overhead_tokens >= 0)),
    CONSTRAINT verification_reports_requested_by_type_check CHECK ((requested_by_type = ANY (ARRAY[1, 2, 3]))),
    CONSTRAINT verification_reports_scope_check CHECK (((scope >= 1) AND (scope <= 6))),
    CONSTRAINT verification_reports_state_check CHECK (((state >= 1) AND (state <= 5))),
    CONSTRAINT verification_reports_suspicion_score_check CHECK (((suspicion_score >= 0) AND (suspicion_score <= 100)))
);


--
-- Name: COLUMN verification_reports.overhead_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_reports.overhead_tokens IS 'V17 实测附加量上限 max（D18；max 低于 overhead_min_tokens 时整组按 0）；NULL = 本次没测或没有样本';


--
-- Name: COLUMN verification_reports.overhead_min_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_reports.overhead_min_tokens IS 'V17 实测附加量最小值';


--
-- Name: COLUMN verification_reports.overhead_median_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_reports.overhead_median_tokens IS 'V17 实测附加量中位数（每条提示词先取自己的中位数，再在提示词之间取中位数，避免最短请求样本多而压过其他内容）';


--
-- Name: COLUMN verification_reports.overhead_cache_ppm; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_reports.overhead_cache_ppm IS 'V17 样本里附加部分的缓存命中比例中位数（ppm，min(上游缓存读, 附加量) ÷ 附加量）；没有缓存读上报为 0';


--
-- Name: COLUMN verification_reports.overhead_prompt_tokens; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN verification_reports.overhead_prompt_tokens IS 'V17 每条提示词的附加量（各自中位数），探活汇总时与探活观测合并更新生效中位数 / 最小值';


--
-- Name: verification_self_tests; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE verification_self_tests (
    id bigint NOT NULL,
    listing_id bigint NOT NULL,
    seller_id bigint NOT NULL,
    state smallint DEFAULT 1 NOT NULL,
    stream boolean DEFAULT false NOT NULL,
    prompt text,
    result jsonb,
    lease_until timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    CONSTRAINT verification_self_tests_state_check CHECK (((state >= 1) AND (state <= 4)))
);


--
-- Name: wallet_transactions; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE wallet_transactions (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    ledger smallint NOT NULL,
    type smallint NOT NULL,
    amount bigint NOT NULL,
    balance_after bigint NOT NULL,
    ref_type smallint NOT NULL,
    ref_id bigint NOT NULL,
    remark text,
    operator_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT wallet_transactions_ledger_check CHECK (((ledger >= 1) AND (ledger <= 4))),
    CONSTRAINT wallet_transactions_type_check CHECK (((type >= 1) AND (type <= 11)))
);


--
-- Name: wallets; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE wallets (
    user_id bigint NOT NULL,
    cash_refundable bigint DEFAULT 0 NOT NULL,
    cash_transferred bigint DEFAULT 0 NOT NULL,
    gift bigint DEFAULT 0 NOT NULL,
    frozen bigint DEFAULT 0 NOT NULL,
    total_credited bigint DEFAULT 0 NOT NULL,
    total_consumed bigint DEFAULT 0 NOT NULL,
    engine_drift bigint DEFAULT 0 NOT NULL,
    engine_budget bigint DEFAULT 0 NOT NULL,
    alert_threshold bigint,
    version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    outflow_frozen_at timestamp with time zone,
    outflow_frozen_reason text,
    alert_notified_at timestamp with time zone,
    budget_synced_at timestamp with time zone,
    alert_configured_at timestamp with time zone,
    alert_auto boolean,
    CONSTRAINT wallets_check CHECK (((gift >= 0) AND (frozen >= 0) AND (cash_transferred >= 0)))
);


--
-- Name: COLUMN wallets.alert_configured_at; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN wallets.alert_configured_at IS 'T-B15 余额预警最近一次被设置（买家改 / 关，或首次充值到账系统自动开）的时间；为空 = 从没设置过';


--
-- Name: COLUMN wallets.alert_auto; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON COLUMN wallets.alert_auto IS 'T-B15 当前预警线是系统在首次充值时自动设的（true）；买家改过或关过为 false；为空 = 从没设置过';


--
-- Name: webhook_deliveries; Type: TABLE; Schema: -; Owner: -
--

CREATE TABLE webhook_deliveries (
    id bigint NOT NULL,
    webhook_id bigint NOT NULL,
    user_id bigint NOT NULL,
    event text NOT NULL,
    event_key text NOT NULL,
    payload jsonb NOT NULL,
    is_test boolean DEFAULT false NOT NULL,
    status smallint DEFAULT 1 NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    http_status integer,
    last_error text,
    duration_ms integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_try_at timestamp with time zone,
    delivered_at timestamp with time zone,
    CONSTRAINT webhook_deliveries_status_check CHECK ((status = ANY (ARRAY[1, 2, 3, 4])))
);


--
-- Name: dispute_events id; Type: DEFAULT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_events ALTER COLUMN id SET DEFAULT nextval('dispute_events_id_seq'::regclass);


--
-- Data for Name: account_group_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: account_group_members; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: account_group_state; Type: TABLE DATA; Schema: -; Owner: -
--

INSERT INTO account_group_state (id, watermark, last_full_at, last_full_nodes, last_full_groups) VALUES (1, NULL, NULL, NULL, NULL);


--
-- Data for Name: account_group_trades; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: account_groups; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: account_signal_exclusions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: account_suspects; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: acct_days; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: acct_month_exports; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: acct_subjects; Type: TABLE DATA; Schema: -; Owner: -
--

INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('bank', '1002', '银行存款', 1, 1, 10, '对公收付款：对公充值、卖家结算付款、采购付款与退款、保证金收退、追偿收款', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('pay_wechat', '101201', '其他货币资金-微信支付', 1, 1, 20, '微信充值与退款', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('pay_alipay', '101202', '其他货币资金-支付宝', 1, 1, 30, '支付宝充值与退款', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('po_prepaid', '1123', '预付账款-平台采购', 1, 1, 40, '采购单预付余额（po_ledger.amount）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('recovery_receivable', '122101', '其他应收款-采购追偿', 1, 1, 50, '平台采购追偿应收（po_recovery_ledger）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('seller_debt', '122102', '其他应收款-卖家欠款', 1, 1, 60, '卖家 debt 科目', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('bad_debt_allowance', '1231', '坏账准备', 1, 2, 70, '买家欠款核销（platform_ledgers bad_debt）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('vat_input', '22210101', '应交税费-应交增值税-进项税额', 2, 1, 80, '采购对账单登记的专票税额', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('vat_output', '22210102', '应交税费-应交增值税-销项税额', 2, 2, 90, '月末按收入价税分离（acct_output_vat_rate_ppm）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('buyer_prepaid', '2203', '预收账款-买家余额', 2, 2, 100, '钱包充值余额：可退 + 转入 + 退款冻结中（欠款为负数）；赠送余额不入账', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('seller_payable', '220201', '应付账款-应付卖家', 2, 2, 110, '卖家 pending + payable + requested（不含自营卖家）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('seller_unposted', '220202', '应付账款-应付卖家（待过账）', 2, 2, 120, '已扣买家、还没过账进卖家科目的结算明细', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('po_payable', '220203', '应付账款-应付采购款', 2, 2, 130, '采购单应付余额（po_ledger.payable_delta）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('seller_deposit', '224101', '其他应付款-卖家保证金', 2, 2, 140, '卖家 deposit 科目（含平台采购履约保证金）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('suspense', '224198', '其他应付款-待查差异', 2, 2, 150, '生成时对不上的差额、认不出的台账类型；正常恒为 0', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('clearing', '224199', '其他应付款-待清算', 2, 2, 160, '同一事务里两本台账之间的过渡（调整明细与调账单、暂挂收入抵扣）；每天结束恒为 0', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('fee_income', '600101', '主营业务收入-平台佣金', 5, 2, 200, '结算明细的平台服务费', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('self_income', '600102', '主营业务收入-自营及平台采购', 5, 2, 210, '自营卖家（含平台采购挂牌）的成交额', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('po_cost', '640101', '主营业务成本-平台采购', 4, 1, 220, '预付抵扣与记应付的采购成本；取得专票时转出进项税', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('po_cost_deduction', '640102', '主营业务成本-采购扣款冲减', 4, 1, 230, '质量扣款（贷方，冲减采购成本）', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('gift_expense', '660101', '销售费用-赠送余额消耗', 5, 1, 240, '买家用赠送余额消费；争议退回赠送时冲回', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('verify_cost', '660201', '管理费用-验真成本', 5, 1, 250, '探针调用结给卖家的钱', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('rounding', '660301', '财务费用-尾差', 5, 1, 260, '采购尾差抹零、导出取整差', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('bad_debt_loss', '6702', '信用减值损失', 5, 1, 270, '买家欠款核销', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('other_income', '630101', '营业外收入-不结算款', 5, 2, 280, '冲正了卖家、没退给买家的部分', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('compensation', '671101', '营业外支出-赔付', 5, 1, 290, '赔付明细', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('adjust_pl', '671102', '营业外支出-调账损益', 5, 1, 300, '钱包、卖家科目的人工调账', NULL, '2026-11-27 04:47:30.691336+00');
INSERT INTO acct_subjects (role, code, name, category, direction, sort, note, updated_by, updated_at) VALUES ('forfeit_loss', '671103', '营业外支出-预付作废', 5, 1, 310, '采购单到期作废的未用预付', NULL, '2026-11-27 04:47:30.691336+00');


--
-- Data for Name: acct_voucher_lines; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: acct_vouchers; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: adjustments; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: agreement_render_params; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: agreement_signatures; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: agreements; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: announcements; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: api_key_disclosure_acks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: api_keys; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: asset_probe_tasks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: asset_versions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: assets; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: audit_chain_roots; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: audit_logs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: auto_actions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: auto_breaker_trips; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: auto_review_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: auto_sample_runs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: bank_export_batches; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: bank_export_items; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: bank_import_rows; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: bank_imports; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: buyer_bill_runs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: buyer_bills; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: buyer_webhooks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: catalog_gap_sellers; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: catalog_gaps; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: channel_secrets; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: cloud_credentials; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: concentration_clearances; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: concentration_whitelist; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: contact_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: content_hit_view_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: content_hits; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: content_safety_words; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: coupon_batches; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: coupon_codes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: coupon_denials; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: disclosure_versions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: dispute_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: dispute_items; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: disputes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: egress_denied_logs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: egress_retired_routes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: email_deliveries; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: email_dev_inbox; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: engine_sync_tasks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: engine_user_keys; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: fee_rebates; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: files; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: gateway_blocklist; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: gateway_rejections; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: identity_signals; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: identity_verification_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: identity_verifications; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: income_auto_transfer_rules; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: income_transfers; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: init_import_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: invoice_checks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: invoice_profiles; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: key_budget_scans; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: kyc_audits; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_audits; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_auto_retests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_metrics; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_metrics_history; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_overhead_stats; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_pause_notes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_price_rules; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_prices; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_reviews; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_route_daily; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listing_trust_baselines; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: listings; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: market_model_stats; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: market_price_daily; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: market_price_hourly; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: messages; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: models_catalog; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: notify_settings; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: official_endpoints; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: payout_accounts; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: platform_accounts; Type: TABLE DATA; Schema: -; Owner: -
--

INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('fee_income', '服务费收入', 0, 0, '2026-11-27 04:47:25.824568+00');
INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('marketing_gift', '营销费用（赠金消耗）', 0, 0, '2026-11-27 04:47:25.824568+00');
INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('verify_cost', '验真成本', 0, 0, '2026-11-27 04:47:25.824568+00');
INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('bad_debt', '坏账', 0, 0, '2026-11-27 04:47:25.824568+00');
INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('prepaid', '预收款', 0, 0, '2026-11-27 04:47:25.824568+00');
INSERT INTO platform_accounts (code, name, balance, posted_through, updated_at) VALUES ('self_operated', '自营收入', 0, 0, '2026-11-27 04:47:25.824568+00');


--
-- Data for Name: platform_ledgers; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: playground_keys; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_availability_checks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_deductions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_grade_reviews; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_hold_consumed; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_hold_consumed_review; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_ledger; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_payments; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_recovery_ledger; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_renewals; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_sale_price_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_statements; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_stmt_claims; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: po_supplier_invoices; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: project_billed_seq; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: project_budget_scans; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: projects; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: purchase_order_items; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: purchase_orders; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: recharge_order_handoffs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: recharge_orders; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: recharge_refunds; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: recharge_returns; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: reconcile_diffs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: reconcile_listing_gaps; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: reconcile_runs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: referral_rewards; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: related_party_links; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: risk_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: routing_prefs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_balances; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_case_holds; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_case_reviews; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_cases; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_grade_history; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_grade_overrides; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_grade_runs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_grades; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_invoice_checks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_invoices; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_ledgers; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_profile_change_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_profiles; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: seller_settle_prefs; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: sensitive_pi_consents; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: service_fee_rules; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: setting_change_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: settlement_entries; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: settlement_entry_actions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: settlement_requests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: settlement_reversal_splits; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: staff; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: staff_identities; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: staff_notifications; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: staff_todo_marks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: statement_concentration_reviews; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: statement_late_disputes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: statements; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: status_incident_updates; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: status_incidents; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: supplier_app_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: supplier_applications; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: supplier_platforms; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: supplier_profiles; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: system_settings; Type: TABLE DATA; Schema: -; Owner: -
--

INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('individual_settlement_enabled', 'false', 'A10 个人卖家能否发起结算申请；默认关闭，待老板确认（税务处理需税务师确认）', NULL, '2026-11-27 04:47:27.307435+00', 'false');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('kyc_required_amount', '1000000000', 'A35 未实名用户累计充值上限（1,000 元）；工作假设，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '1000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('buy_requires_kyc', 'false', 'A35 打开后创建 Key 和充值前都要求实名', NULL, '2026-11-27 04:47:27.307435+00', 'false');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('accounts_per_identity', '1', '同一证件可实名的账号数', NULL, '2026-11-27 04:47:27.307435+00', '1');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('reg_per_ip', '5', '同一 IP 每日注册上限', NULL, '2026-11-27 04:47:27.307435+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('min_balance', '10000', '可用余额低于它返回 402 insufficient_balance（0.01 元）', NULL, '2026-11-27 04:47:27.307435+00', '10000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('recharge_min', '10000000', '充值单笔下限（10 元）', NULL, '2026-11-27 04:47:27.307435+00', '10000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('recharge_max_online', '5000000000', '在线充值单笔上限（5,000 元，示意）', NULL, '2026-11-27 04:47:27.307435+00', '5000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('first_recharge_max', '500000000', '新用户首充上限（500 元，示意）', NULL, '2026-11-27 04:47:27.307435+00', '500000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_window_days', '360', '充值可退款期限（天，示意）', NULL, '2026-11-27 04:47:27.307435+00', '360');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_count_max', '3', '单笔订单最多退款次数', NULL, '2026-11-27 04:47:27.307435+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_fast_hours', '24', '退款快速通道时限（小时）', NULL, '2026-11-27 04:47:27.307435+00', '24');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overspend_alert', '5000000', '单用户超支告警阈值（5 元）', NULL, '2026-11-27 04:47:27.307435+00', '5000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('hold_days_default', '8', '观察期默认天数 = 争议期 7 天 + 1 天（10.2）；键名由底座定', NULL, '2026-11-27 04:47:27.307435+00', '8');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('hold_days_max', '15', '观察期上限；默认值，待老板确认。调大前须先调大 SpendLogs、usage_ingest_keys、request_meters 的保留期', NULL, '2026-11-27 04:47:27.307435+00', '15');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('statement_day', '10', '每月几号生成上一自然月的对账单', NULL, '2026-11-27 04:47:27.307435+00', '10');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('settle_min', '100000000', '结算申请最低金额（100 元）', NULL, '2026-11-27 04:47:27.307435+00', '100000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('settle_review_threshold', '50000000000', '结算申请超过该金额需超管复核（50,000 元）；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('payout_account_cooldown_days', '3', '收款账户修改后的冷却期（天），期内不能发起结算申请', NULL, '2026-11-27 04:47:27.307435+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('income_transfer_min', '1000000', 'A07 随时转单笔下限（1 元）', NULL, '2026-11-27 04:47:27.307435+00', '1000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('income_transfer_daily_max', '5000000000', 'A07 随时转单日上限（5,000 元，示例）；待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '5000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('debt_writeoff_days', '90', '欠款核销天数', NULL, '2026-11-27 04:47:27.307435+00', '90');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('deposit_refund_days', '30', '保证金退还等待天数', NULL, '2026-11-27 04:47:27.307435+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('rebate_gmv_cap', '200000000000', '10.5 服务费返还限前多少成交额（200,000 元）；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '200000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('rebate_days', '90', '10.5 服务费返还限卖出能力开通后多少天；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '90');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('concentration_min_amount', '1000000000', '12.3 A4 集中度检查的金额门槛（1,000 元）；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '1000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('buyer_concentration_max_ppm', '500000', '单一买家占卖家成交额上限（50%）', NULL, '2026-11-27 04:47:27.307435+00', '500000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('top3_concentration_max_ppm', '800000', '前三买家占卖家成交额上限（80%）', NULL, '2026-11-27 04:47:27.307435+00', '800000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('spike_ratio', '10', 'Key 用量突增倍数', NULL, '2026-11-27 04:47:27.307435+00', '10');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('spike_min', '20000000', 'Key 用量突增的最低金额（20 元）', NULL, '2026-11-27 04:47:27.307435+00', '20000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('ip_count_max', '20', '单 Key 每日调用 IP 数上限', NULL, '2026-11-27 04:47:27.307435+00', '20');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('max_body_mb', '4', '请求体上限（MB）', NULL, '2026-11-27 04:47:27.307435+00', '4');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('key_retention_days', '7', 'Key 删除后的元数据保留天数', NULL, '2026-11-27 04:47:27.307435+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_reject_alert_ppm', '800000', '买家争议驳回率告警阈值', NULL, '2026-11-27 04:47:27.307435+00', '800000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dns_change_alert', '5', '资产解析地址变更次数告警阈值', NULL, '2026-11-27 04:47:27.307435+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('cap_grace_days', '7', '挂牌价高于新限价上限的宽限天数，超期暂停（price_cap）；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('price_change_daily_max', '3', '每个 listing 每 24 小时改价次数上限', NULL, '2026-11-27 04:47:27.307435+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('fx_update_threshold_ppm', '20000', '参考价汇率波动超过该比例时更新（2%）', NULL, '2026-11-27 04:47:27.307435+00', '20000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('composite_price_weights', '{"in": 3, "out": 1}', 'A34 综合单价 = (3 × 输入价 + 输出价) ÷ 4（比例为示意）', NULL, '2026-11-27 04:47:27.307435+00', '{"in": 3, "out": 1}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('default_listing_rpm', '60', 'A31 卖家未填时的 RPM', NULL, '2026-11-27 04:47:27.307435+00', '60');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('default_listing_tpm', '200000', 'A31 卖家未填时的 TPM', NULL, '2026-11-27 04:47:27.307435+00', '200000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('allowed_ports', '[443]', '7.2 卖家接口地址允许的端口', NULL, '2026-11-27 04:47:27.307435+00', '[443]');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('low_price_watch_days', '14', '低于限价下限的挂牌进入低价观察期的天数', NULL, '2026-11-27 04:47:27.307435+00', '14');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('new_listing_days', '14', '新挂牌扶持期（天）', NULL, '2026-11-27 04:47:27.307435+00', '14');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('new_listing_share_cap_ppm', '100000', '新挂牌流量份额上限（10%）', NULL, '2026-11-27 04:47:27.307435+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('suspicious_discount_ppm', '500000', '低于同模型最低价该比例视为可疑（50%）', NULL, '2026-11-27 04:47:27.307435+00', '500000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('pause_max_days', '30', '暂停超过该天数自动下架', NULL, '2026-11-27 04:47:27.307435+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_daily_max', '3', 'A23 卖家申请重新验真每 listing 每 24 小时次数', NULL, '2026-11-27 04:47:27.307435+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('self_test_daily_max', '20', '卖家自测每 listing 每日次数', NULL, '2026-11-27 04:47:27.307435+00', '20');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('probe_daily_budget', '20000000', 'A23 每 listing 每日探针预算（20 元）；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '20000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_token_budget', '200000', 'A23 单次验真 token 上限；默认值，待老板确认', NULL, '2026-11-27 04:47:27.307435+00', '200000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('fingerprint_daily', '2', '每 listing 每日指纹抽检次数', NULL, '2026-11-27 04:47:27.307435+00', '2');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('usage_tolerance_in_ppm', '50000', '5.5 上游输入 token 高报容差（5%，示意）', NULL, '2026-11-27 04:47:27.307435+00', '50000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('usage_tolerance_out_ppm', '100000', '5.5 上游输出 token 高报容差（10%，示意）', NULL, '2026-11-27 04:47:27.307435+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('usage_tolerance_ratio_extra_ppm', '50000', '5.5 ratio 法模型容差另加的比例（5 个百分点，示意）', NULL, '2026-11-27 04:47:27.307435+00', '50000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('usage_abs_floor', '50', '5.5 短请求不触发偏差判定的 token 下限', NULL, '2026-11-27 04:47:27.307435+00', '50');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('metering_mismatch_warn_ppm', '20000', '5.3 近 1 小时超容差占比降权阈值（2%）', NULL, '2026-11-27 04:47:27.307435+00', '20000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('metering_mismatch_pause_ppm', '100000', '5.3 近 24 小时超容差占比暂停阈值（10%）', NULL, '2026-11-27 04:47:27.307435+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('estimated_usage_max_ppm', '50000', '估算计费占比上限（5%）', NULL, '2026-11-27 04:47:27.307435+00', '50000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('recon_tolerance_ppm', '100', '对账金额容差（万分之一）', NULL, '2026-11-27 04:47:27.307435+00', '100');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('ttft_max_ms', '10000', '首字延迟上限（毫秒）', NULL, '2026-11-27 04:47:27.307435+00', '10000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('market_min_samples', '50', '24 小时样本数低于它的质量列显示「—」', NULL, '2026-11-27 04:47:27.307435+00', '50');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_window_days', '7', '成交后可发起争议的天数', NULL, '2026-11-27 04:47:27.307435+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_reply_hours', '48', '卖家回应时限（小时）', NULL, '2026-11-27 04:47:27.307435+00', '48');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_decide_days', '5', '运营裁决时限（工作日）', NULL, '2026-11-27 04:47:27.307435+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('max_response_mb', '32', '非流式响应体上限（MB）', NULL, '2026-11-27 04:47:27.307435+00', '32');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('max_stream_mb', '64', '流式响应总量上限（MB）', NULL, '2026-11-27 04:47:27.307435+00', '64');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('max_chunk_kb', '1024', '流式单个分片上限（KB）', NULL, '2026-11-27 04:47:27.307435+00', '1024');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('stream_timeout_seconds', '60', '首字超时（秒）', NULL, '2026-11-27 04:47:27.307435+00', '60');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('connect_timeout_seconds', '10', '上游建连超时（秒）', NULL, '2026-11-27 04:47:27.307435+00', '10');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('replay_max_bytes', '1048576', '首字节前失败可重试的请求体上限（1MB）', NULL, '2026-11-27 04:47:27.307435+00', '1048576');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('speed_outlier_ratio_ppm', '2000000', '02 5.1 V15 速度画像：输出速度高于基线上界的该倍数进灰区（2 倍，示意）', NULL, '2026-11-27 04:47:27.307435+00', '2000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_id_uniqueness_n', '5', '02 5.1 V3/V12 非流式、流式各调用次数（响应 ID 唯一性与延迟基线共用）', NULL, '2026-11-27 04:47:27.307435+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_rate_probe_seconds', '30', '02 5.1 V9 限速探测持续秒数（以声明 RPM 的 50% 发送）', NULL, '2026-11-27 04:47:27.307435+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_channel_wait_minutes', '15', '验真 deployment 注册等待上限（分钟），超时记出错、不出结论', NULL, '2026-11-27 04:47:27.307435+00', '15');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_full_interval_days', '30', '02 5.2 全量复验间隔（天）', NULL, '2026-11-27 04:47:27.307435+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_liveness_minutes', '5', '02 5.2 轻量探活间隔（分钟）', NULL, '2026-11-27 04:47:27.307435+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_retest_max_minutes', '120', '02 5.3 抽检灰区后加测的最晚时间（分钟）', NULL, '2026-11-27 04:47:27.307435+00', '120');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('verify_long_context_max_tokens', '120000', 'V7 长上下文单次最多发送的 token（受 verify_token_budget 约束，1a 简化）', NULL, '2026-11-27 04:47:27.307435+00', '120000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('tokenizer_tolerance_ppm', '30000', 'V5 分词指纹与基线的允许偏差（3%，且至少 2 token）', NULL, '2026-11-27 04:47:27.307435+00', '30000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('fingerprint_weights', '{"V5": 30, "V6": 25, "V10": 15, "V14": 10, "V15": 20}', '03 4.1 指纹可疑分权重（0–100，配置项，上线后校准）', NULL, '2026-11-27 04:47:27.307435+00', '{"V5": 30, "V6": 25, "V10": 15, "V14": 10, "V15": 20}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('gateway_key_rpm', '600', '网关单个 Key 每分钟请求数上限（文档只说「有默认限速」，600 为网关代码默认值）', NULL, '2026-11-27 04:47:27.446379+00', '600');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('gateway_ip_rpm', '1200', '网关单个来源 IP 每分钟请求数上限（1200 为网关代码默认值）', NULL, '2026-11-27 04:47:27.446379+00', '1200');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('settle_invoice_timeout_days', '30', '02 10.4：结算申请超过多少天未开票自动取消', NULL, '2026-11-27 04:47:27.4559+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_appeal_workdays', '3', '02 11.2：裁决后可申请超管复核的工作日数', NULL, '2026-11-27 04:47:27.4559+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('statement_generate_hour', '2', '02 10.3：statement_day 当天北京时间几点后出单（在日对账、观察期届满任务之后）', NULL, '2026-11-27 04:47:27.4559+00', '2');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('low_success_pause_ppm', '800000', '5.3 近 24 小时成功率低于该值（80%）且样本 ≥ market_min_samples 自动暂停，pause_reason=low_success', NULL, '2026-11-27 04:47:27.680059+00', '800000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('metering_sum_pause_ppm', '50000', '5.3 近 24 小时上游 token 汇总高于平台计数超过该比例（5%）自动暂停，pause_reason=metering', NULL, '2026-11-27 04:47:27.680059+00', '50000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('reconcile_gap_pause_days', '2', '5.3 网关成功记录多于 SpendLogs 连续该天数自动暂停，pause_reason=reconcile', NULL, '2026-11-27 04:47:27.686795+00', '2');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('reconcile_gap_min', '1', '5.3 当日缺行条数达到该值才计为「为正」', NULL, '2026-11-27 04:47:27.686795+00', '1');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('offline_payee', '{"bank": "", "name": "", "account": ""}', 'P14 对公转账的平台收款账户：name 户名、bank 开户行、account 账号；任一项为空时界面提示联系平台财务', NULL, '2026-11-27 04:47:27.70515+00', '{"bank": "", "name": "", "account": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('platform_invoice_info', '{"name": "", "tax_no": "", "bank_account": "", "address_phone": ""}', 'P28 卖家向平台开票用的平台开票信息：name 名称（抬头）、tax_no 纳税人识别号、address_phone 地址电话、bank_account 开户行及账号；任一项为空时界面提示联系平台财务', NULL, '2026-11-27 04:47:27.917511+00', '{"name": "", "tax_no": "", "bank_account": "", "address_phone": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_min_tokens', '100', 'A46 实测附加量低于该值按 0（纯净）', NULL, '2026-11-27 04:47:28.347179+00', '100');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_increase_pause_ppm', '200000', 'A46 最近实测高于基线该比例（20%）且绝对差 > overhead_increase_abs 时暂停，pause_reason=overhead', NULL, '2026-11-27 04:47:28.347179+00', '200000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_increase_abs', '1000', 'A46 附加量变大判定的绝对下限（token）', NULL, '2026-11-27 04:47:28.347179+00', '1000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_ref_request_tokens', '4000', 'A47 buyer 挂牌每次固定成本折入综合单价的参考请求规模（token）', NULL, '2026-11-27 04:47:28.347179+00', '4000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_unstable_abs', '1000', 'A53 附加量不固定判定：max − min ≥ max(该值, overhead_unstable_ppm × max)', NULL, '2026-11-27 04:47:28.601828+00', '1000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_unstable_ppm', '100000', 'A53 附加量不固定判定的比例（10%）', NULL, '2026-11-27 04:47:28.601828+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_cache_window_days', '7', 'A54 附加部分缓存命中比例与附加量分布的滚动窗口（天）', NULL, '2026-11-27 04:47:28.601828+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_cache_min_samples', '20', 'A54 买家实际流量样本少于该值时缓存命中比例取验真值', NULL, '2026-11-27 04:47:28.601828+00', '20');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('meter_uncalibrated_share_ppm', '100000', '平台计数：请求里超出基线覆盖范围的「没拟合分量」折合 token 占比超过它（ppm）时，该侧交叉校验只记录不改判（00 A55）；改了要在管理端重新拟合基线才生效', NULL, '2026-11-27 04:47:28.661221+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_cache_live_min_samples', '5', 'A54 买家流量不足时，探活样本（附加部分缓存命中）达到该数才用探活中位数作生效值，否则用验真第一个样本', NULL, '2026-11-27 04:47:28.682942+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('overhead_buyer_check_min_samples', '20', 'D25 buyer 承担挂牌整体核对：买家流量不封顶观测少于该值时不核对', NULL, '2026-11-27 04:47:28.682942+00', '20');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_prepay_cap', '200000000000', 'D33 单个供应商未消耗预付总额上限（20 万元）', NULL, '2026-11-27 04:47:28.813848+00', '200000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_prepay_days', '30', 'D33 未消耗预付上限不超过近 30 天该资产日均成交 × 该天数', NULL, '2026-11-27 04:47:28.813848+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_prepay_new_cap', '10000000000', 'D33 没有成交记录的供应商首单预付上限（1 万元）', NULL, '2026-11-27 04:47:28.813848+00', '10000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_overshoot_ppm', '10000', '方案 9.4 用完时允许穿透上限 = 单日预估消耗 × 该比例（1%），超过记风控告警', NULL, '2026-11-27 04:47:28.813848+00', '10000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_confirm_timeout_days', '7', '方案第 4 节 供应商 7 天未确认自动取消', NULL, '2026-11-27 04:47:28.813848+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_golive_timeout_days', '7', '方案第 4 节 上线验真 7 天未通过终止采购单', NULL, '2026-11-27 04:47:28.813848+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_platform_seller', '""', 'D36 平台采购挂牌的主体（平台内部卖家 usr_…）；为空时取唯一的自营卖家', NULL, '2026-11-27 04:47:28.813848+00', '""');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('seller_grade_rules', '{}', 'D39 卖家等级规则（JSON，缺省的键取代码默认值，见 server/README「可信报告与卖家等级」与 /api/market/trust-methodology）', NULL, '2026-11-27 04:47:29.327033+00', '{}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('trust_report_params', '{}', 'D38 可信报告偏差判定参数（JSON，缺省的键取代码默认值）', NULL, '2026-11-27 04:47:29.327033+00', '{}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('seller_grade_watch_weight_ppm', '500000', 'D39 卖家等级为「观察」时挂牌路由权重乘的系数（ppm，默认 0.5），pricing.weights 每 5 分钟应用', NULL, '2026-11-27 04:47:29.327033+00', '500000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_deposit_ratio_ppm', '200000', '方案 9.2 履约保证金 = 预付总额 × 该比例（20%），向上取整到分', NULL, '2026-11-27 04:47:29.52901+00', '200000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_deposit_full_threshold', '50000000000', '方案 9.2 全额预付总额超过该值（5 万元）要求保证金', NULL, '2026-11-27 04:47:29.52901+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_deposit_relay', 'true', '方案 9.2 采购行含中转类挂牌（source_tag = relay）且有预付时要求保证金', NULL, '2026-11-27 04:47:29.52901+00', 'true');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_deduction_appeal_days', '7', '方案第 8 节 扣款通知后供应商申辩期（天），逾期未申辩自动生效', NULL, '2026-11-27 04:47:29.52901+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_deduction_super_threshold', '50000000000', '方案第 11 节 单张扣款超过该值（5 万元）财务复核后再经超管', NULL, '2026-11-27 04:47:29.52901+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_review_threshold', '50000000000', 'D33 采购单预付总额超过该值（5 万元）时须超管审批；D84 起单管理员模式下提交即发出（审批人记提交人），只在多人模式下生效', NULL, '2026-11-27 04:47:35.047687+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_statement_day', '3', '采购对账单生成日（北京时间每月该日生成上一自然月，留 2 天给在途入账与对账补录）', NULL, '2026-11-27 04:47:29.52901+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_statement_confirm_days', '7', '采购对账单供应商确认期（天），逾期视为确认', NULL, '2026-11-27 04:47:29.52901+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_grade_cap_factor_ppm', '{"watch": 500000, "normal": 1000000, "preferred": 2000000, "suspended": 0}', '方案 9.1 / D39 未消耗预付上限按卖家等级的系数（优选 ×2、正常 ×1、观察 ×0.5、暂停 0）', NULL, '2026-11-27 04:47:29.52901+00', '{"watch": 500000, "normal": 1000000, "preferred": 2000000, "suspended": 0}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_quality_defaults', '{"response": {"fix_ppm": 50000, "plan_ppm": 20000, "fix_hours": 72, "plan_hours": 24, "respond_ppm": 10000, "window_days": 30, "respond_hours": 4}, "availability": {"cap_ppm": 300000, "step_ppm": 10000, "target_ppm": 990000, "deduct_ppm_per_step": 50000}, "substitution": {"clawback": true, "penalty_ppm": 0}}', '方案第 8 节 新采购单默认质量扣款规则（运营起草时可改，随采购单审批与签署）', NULL, '2026-11-27 04:47:29.52901+00', '{"response": {"fix_ppm": 50000, "plan_ppm": 20000, "fix_hours": 72, "plan_hours": 24, "respond_ppm": 10000, "window_days": 30, "respond_hours": 4}, "availability": {"cap_ppm": 300000, "step_ppm": 10000, "target_ppm": 990000, "deduct_ppm_per_step": 50000}, "substitution": {"clawback": true, "penalty_ppm": 0}}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('trust_appeal_reply_days', '5', 'D38、D45 卖家对可信报告、等级申诉后运营出结论的期限（工作日，跳过周六周日，从提交起算）', NULL, '2026-11-27 04:47:29.890368+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_refund_pay_days', '15', 'D48 退还未用预付的到账期限（自然日，自退还批次生成起）；逾期未到账转追偿并从开放市场收入抵扣', NULL, '2026-11-27 04:47:30.576115+00', '15');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_recovery_pay_days', '15', 'D48 追偿应收的付款期限（自然日，自扣款生效或转追偿起）；逾期后自动抵扣、限制结算申请与转入余额', NULL, '2026-11-27 04:47:30.576115+00', '15');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_overdue_remind_days', '3', 'D48 退还、追偿到期前提前几天站内信提醒（0 = 不提醒）', NULL, '2026-11-27 04:47:30.576115+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('acct_output_vat_rate_ppm', '60000', 'D49 会计分录月末计提销项税的税率（6% = 60000；设 0 不计提）；平台佣金与自营收入同一税率是工作假设，以税务师确认为准', NULL, '2026-11-27 04:47:30.691336+00', '60000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('invoice_buyer_name', '""', 'D49 平台开票信息：购买方名称（采购发票查验时比对；为空不比）', NULL, '2026-11-27 04:47:30.691336+00', '""');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('invoice_buyer_tax_id', '""', 'D49 平台开票信息：购买方纳税人识别号（采购发票查验时比对；为空不比）', NULL, '2026-11-27 04:47:30.691336+00', '""');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('auto_repeat_window_days', '7', 'D50 反复出现的统计窗口（天）：同一对象在窗口内被同类规则自动处理达到 auto_repeat_max 次后，下一次转人工', NULL, '2026-11-27 04:47:30.994326+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('auto_repeat_max', '3', 'D50 反复出现的次数上限（第 4 次起转人工并标「反复出现」）', NULL, '2026-11-27 04:47:30.994326+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_auto_daily_total', '20000000000', 'D50 充值退款自动退全平台单日合计熔断额（2 万元，微元）；超过后当天其余转人工', NULL, '2026-11-27 04:47:30.994326+00', '20000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_auto_refund_daily_total', '2000000000', 'D50 争议自动退款全平台单日合计熔断额（2,000 元，微元）；超过后当天其余转人工', NULL, '2026-11-27 04:47:30.994326+00', '2000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('settle_auto_daily_total', '500000000000', 'D50 结算申请自动初审全平台单日合计熔断额（50 万元，微元）；超过后当天其余转人工', NULL, '2026-11-27 04:47:30.994326+00', '500000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('listing_audit_ratio_ppm', '100000', 'D55 Z01 免审上架事后抽查比例（10% = 100000）', NULL, '2026-11-27 04:47:31.508801+00', '100000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('listing_new_seller_days', '14', 'D55 Z01 新卖家天数：开通不满这些天的免审上架 100% 抽查、指纹抽检加密到每 2 小时、抽查前对账单不自动锁定', NULL, '2026-11-27 04:47:31.508801+00', '14');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('listing_audit_workdays', '3', 'D55 Z01 免审抽查的处理期限（工作日）；卖家有超期未处理的抽查时，其后续挂牌暂停免审', NULL, '2026-11-27 04:47:31.508801+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('auto_retest_backoff', '"30m,2h,6h,24h"', 'D55 Z02 自动重测退避节奏（从暂停起算），之后每天一次直到 pause_max_days 自动下架', NULL, '2026-11-27 04:47:31.508801+00', '"30m,2h,6h,24h"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_auto_refund_max', '50000000', 'D55 Z21 争议自动退款单笔上限（50 元，微元）', NULL, '2026-11-27 04:47:31.508801+00', '50000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_auto_refund_count_30d', '3', 'D55 Z21 同一买家 30 天内自动退款超过这个次数后转人工', NULL, '2026-11-27 04:47:31.508801+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_auto_refund_listing_7d', '5', 'D55 Z21 同一挂牌 7 天内自动退款超过这个笔数后转人工并记风控告警', NULL, '2026-11-27 04:47:31.508801+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_auto_refund_appeal_days', '7', 'D55 Z21 卖家对争议自动退款申请人工复核的期限（自然日）', NULL, '2026-11-27 04:47:31.508801+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('dispute_offer_hours', '48', 'D55 Z22 卖家同意部分退款后买家表态期限（小时），不表态视为接受', NULL, '2026-11-27 04:47:31.508801+00', '48');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_auto_max', '500000000', 'D56 Z16 系统直接退款的单笔上限（500 元，微元；与首充上限一致）；买家近 30 天自动退款合计加本笔不超过它的 2 倍', NULL, '2026-11-27 04:47:31.660303+00', '500000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_availability_min_sample_ppm', '800000', 'D57 Z33 可用率样本门槛：有观测的 5 分钟格不到应有格数的这个比例（默认 80%）不起草', NULL, '2026-11-27 04:47:31.802341+00', '800000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('reconcile_tolerance_daily_total', '1000000', 'D57 Z27 每天「容差关闭」的金额差合计上限（微元，默认 1 元）；超过后当天其余差异全部转人工', NULL, '2026-11-27 04:47:31.802341+00', '1000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('key_try_hourly_limit', '20', 'D58 T-B11 API Key「立即试调」每个买家每小时最多几次（按正常计费，一次约一分钱以内）', NULL, '2026-11-27 04:47:31.928978+00', '20');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('statement_deemed_confirm_days', '7', 'D59 Z09 出单后第几天仍未确认视为确认（第 3 天、到期前 1 天提醒）', NULL, '2026-11-27 04:47:31.999879+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('statement_deemed_agreement_version', '""', 'D59 Z09 写有「对账单逾期视为确认」条款的《卖家服务协议》版本号；为空、该版本没生效、卖家没签这一版（或之后的版本）都不触发视为确认', NULL, '2026-11-27 04:47:31.999879+00', '""');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('statement_late_dispute_workdays', '5', 'D59 Z09 视为确认后卖家仍可提异议的工作日数', NULL, '2026-11-27 04:47:31.999879+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('offline_order_expire_days', '7', 'D59 Z20 对公转账订单没上传凭证多少天后自动关闭（对公转账一般 1～3 个工作日到账）', NULL, '2026-11-27 04:47:31.999879+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('bank_export_retention_hours', '24', 'D59 Z14 网银代发文件（含收款账号全号）在系统里保留多少小时，到期清空，需要时作废重导', NULL, '2026-11-27 04:47:31.999879+00', '24');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('bank_format_payout', '{"bom": true, "name": "样例格式（通用 CSV，UTF-8）", "columns": [{"field": "seq", "title": "序号"}, {"field": "name", "title": "收款户名"}, {"field": "account", "title": "收款账号"}, {"field": "bank", "title": "开户行"}, {"field": "kind", "title": "账户类型"}, {"field": "amount", "title": "金额"}, {"field": "memo", "title": "用途"}], "summary": "footer", "amount_unit": "yuan", "summary_title": "合计"}', 'D59 Z14 网银批量代发文件的列（field 取 seq 序号 / name 收款户名 / account 收款账号 / bank 开户行 / kind 对公对私 / amount 金额 / memo 用途单号）；银行格式定下来后按银行模板改列名与顺序', NULL, '2026-11-27 04:47:31.999879+00', '{"bom": true, "name": "样例格式（通用 CSV，UTF-8）", "columns": [{"field": "seq", "title": "序号"}, {"field": "name", "title": "收款户名"}, {"field": "account", "title": "收款账号"}, {"field": "bank", "title": "开户行"}, {"field": "kind", "title": "账户类型"}, {"field": "amount", "title": "金额"}, {"field": "memo", "title": "用途"}], "summary": "footer", "amount_unit": "yuan", "summary_title": "合计"}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('bank_format_receipt', '{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["用途", "附言"], "name": ["收款户名"], "amount": ["金额", "交易金额"], "serial": ["交易流水号", "流水号"], "status": ["处理结果", "状态"], "account": ["收款账号"], "fail_reason": ["失败原因"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计", "success_values": ["成功", "交易成功", "已成功"]}', 'D59 Z14 网银回单 / 代发结果文件的列映射（按表头名找列，可写多个别名）；没有处理结果列的按全部成功', NULL, '2026-11-27 04:47:31.999879+00', '{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["用途", "附言"], "name": ["收款户名"], "amount": ["金额", "交易金额"], "serial": ["交易流水号", "流水号"], "status": ["处理结果", "状态"], "account": ["收款账号"], "fail_reason": ["失败原因"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计", "success_values": ["成功", "交易成功", "已成功"]}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('bank_format_statement', '{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["附言", "摘要", "用途"], "name": ["对方户名"], "debit": ["借方金额", "支出金额"], "amount": ["贷方金额", "收入金额", "金额"], "serial": ["交易流水号", "流水号"], "account": ["对方账号"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计"}', 'D59 Z20 网银流水（收款）文件的列映射；借方（支出）有金额的行不处理', NULL, '2026-11-27 04:47:31.999879+00', '{"name": "样例格式（通用 CSV，UTF-8）", "columns": {"date": ["交易日期", "日期"], "memo": ["附言", "摘要", "用途"], "name": ["对方户名"], "debit": ["借方金额", "支出金额"], "amount": ["贷方金额", "收入金额", "金额"], "serial": ["交易流水号", "流水号"], "account": ["对方账号"]}, "header_row": 1, "amount_unit": "yuan", "date_layout": "2006-01-02", "summary_title": "合计"}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('buyer_invoice_item_name', '"*信息技术服务*模型调用服务费"', 'D60 Z37 买家开票导出的商品和服务名称（税目待税务师确认）', NULL, '2026-11-27 04:47:32.351245+00', '"*信息技术服务*模型调用服务费"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_renewal_lead_days', '30', 'D61 Z30 采购单到期前多少天起草续采单', NULL, '2026-11-27 04:47:32.475471+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('offline_batch_review_max', '50000000000', 'D63 T-O9 对公入账批量复核的单笔上限（微元，默认 5 万元）；经办登记的到账金额超过它、或与订单金额不一致的只能逐笔复核', NULL, '2026-11-27 04:47:32.702228+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('concentration_clear_days', '35', 'D59 Z15 引用人工放行结论的有效天数（方案写 30 天；月度对账单相隔 30～31 天、复核要几天，30 天会让相邻两期刚好错过，取 35 天；老板 2026-11-17 确认，D65）', NULL, '2026-11-27 04:47:32.716264+00', '35');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('concentration_clear_single_ppm', '1500000', 'D59 Z15 自动放行的本笔金额不超过原放行金额的倍数（ppm，1,500,000 = 1.5 倍；老板 2026-11-17 确认，D65）', NULL, '2026-11-27 04:47:32.716264+00', '1500000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('concentration_clear_total_ppm', '3000000', 'D59 Z15 引用同一结论自动放行的累计金额不超过原放行金额的倍数（ppm，3,000,000 = 3 倍；老板 2026-11-17 确认，D65）', NULL, '2026-11-27 04:47:32.716264+00', '3000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('trial_credit_amount', '1000000', 'D67 新用户体验额度（微元，1 元）；注册即发、只能用于自营挂牌、不可退不过期；填 0 关闭。老板 2026-11-17 拍板', NULL, '2026-11-27 04:47:32.720745+00', '1000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('trial_credit_ip_daily', '3', 'D67 同一注册 IP 每天（北京时间）最多发放体验额度的次数，超过的照常注册、不发', NULL, '2026-11-27 04:47:32.720745+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('trial_credit_daily_total', '300000000', 'D67 全平台每天（北京时间）体验额度发放合计上限（微元，300 元），当天发完后照常注册、不发', NULL, '2026-11-27 04:47:32.720745+00', '300000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('refund_frequent_30d', '3', 'A389 管理端退款审核「近 30 天退款次数」超过该值标橙提示（只提示，不改重点审核口径 refund_count_max）', NULL, '2026-11-27 04:47:32.941318+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('price_raise_notice_hours', '72', '涨价生效等待（小时）。00 A390 起默认 72：公示期内近 7 天调用过该挂牌的买家收站内信（与邮件），模型详情与涨价预告页列出', NULL, '2026-11-27 04:47:33.396455+00', '72');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('staff_notify_webhook', '{"url": "", "kind": ""}', 'D54 T-O5 / 00 A390 员工通知同步推送到群机器人（kind: wecom / dingtalk / feishu；url 为空不推送；只接受各家官方机器人地址）。钉钉、飞书的加签密钥放环境变量 ST_STAFF_WEBHOOK_SECRET；worker 经 outbox 发送，超时 5 秒、失败退避重试', NULL, '2026-11-27 04:47:33.396455+00', '{"url": "", "kind": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_inviter_reward', '2000000', '00 A390 邀请奖励：邀请人每邀请成功一人得到的赠送余额（微元，2 元）；被邀请人首次实付后发；只能用于自营挂牌、不可退；两份金额都填 0 关闭邀请奖励', NULL, '2026-11-27 04:47:33.482052+00', '2000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_invitee_reward', '2000000', '00 A390 邀请奖励：被邀请人首次实付后得到的赠送余额（微元，2 元）', NULL, '2026-11-27 04:47:33.482052+00', '2000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_min_recharge', '10000000', '00 A390 邀请奖励：算作「首次实付」的单笔充值到账下限（微元，10 元）', NULL, '2026-11-27 04:47:33.482052+00', '10000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_inviter_daily_max', '5', '00 A390 邀请奖励：同一邀请人每天（北京时间）最多得奖励的次数，超过的这一对都不发', NULL, '2026-11-27 04:47:33.482052+00', '5');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_inviter_monthly_max', '30', '00 A390 邀请奖励：同一邀请人每个自然月（北京时间）最多得奖励的次数，超过的这一对都不发', NULL, '2026-11-27 04:47:33.482052+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('referral_daily_total', '500000000', '00 A390 邀请奖励：全平台每天（北京时间）发放合计上限（微元，500 元，邀请人 + 被邀请人），当天发完后不发', NULL, '2026-11-27 04:47:33.482052+00', '500000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('playground_hourly_limit', '200', '00 A391 Playground 每个买家每小时最多调用次数（对比模式每栏算一次；按正常价格计费）；填 0 不限', NULL, '2026-11-27 04:47:33.8319+00', '200');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('buyer_invoice_notice', '"每月 1 日生成上月账单。确认开票申请后，财务一般在 5 个工作日内开具，开好后可在本页下载；开票信息有误或需要专用发票，请先在本页下方「开票信息」修改后再申请。"', 'D60 T-B10 钱包「账单与发票」页签顶部的开票说明（联系方式、开票周期）', NULL, '2026-11-27 04:47:35.093689+00', '"每月 1 日生成上月账单。确认开票申请后，财务一般在 5 个工作日内开具，开好后可在本页下载；开票信息有误或需要专用发票，请先到「账号设置 › 开票信息」修改后再申请。"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('income_auto_transfer_enabled', 'true', '00 A391 余额不足时自动转入卖出收入：平台总开关（00 A393（补齐）起默认打开，作运营紧急关停用）。卖家在「收入与结算 › 转入记录」自行开启并设置阈值、每次金额、每天上限', NULL, '2026-11-27 04:47:34.270051+00', 'true');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_sync_interval_sec', '1800', 'D82 每个分组 Key 读取上游倍率与用量的间隔（秒，另加 0～10% 随机偏移）', NULL, '2026-11-27 04:47:34.753846+00', '1800');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('operator_entity', '{"name": "示例网络科技有限公司", "uscc": "", "email": "", "phone": "", "address": ""}', '00 D71（1）运营主体：境内站唯一的签约方、收款方、开票方（示例网络科技有限公司）。name 全称、uscc 统一社会信用代码、address 住所、phone 联系电话、email 联系邮箱；协议正文 {{operator.*}}、对账单与账单抬头、平台开票信息都读这里。香港公司不填入（校验拒绝境外主体）。统一社会信用代码、住所、联系方式待填。改动只影响之后登记的协议版本（已登记版本按登记时的快照渲染，文字不变）：要让改动生效须登记新版本协议并按平台规则办法第 12、13 条提前公示（7 日；涉及收费等 15 日），不得直接改了就生效；签署时的取值另有快照（agreement_render_params）', NULL, '2026-11-27 04:47:34.345044+00', '{"name": "示例网络科技有限公司", "uscc": "", "email": "", "phone": "", "address": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_follow_down_stable_sec', '21600', 'D82 自动跟随降价前新成本需连续稳定的时长（秒）', NULL, '2026-11-27 04:47:34.753846+00', '21600');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_follow_down_stable_reads', '12', 'D82 自动跟随降价前需连续读到相同倍率的次数', NULL, '2026-11-27 04:47:34.753846+00', '12');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_loss_alert_margin_ppm', '20000', 'D82 加权净利润率低于该值（2%）时提醒卖家', NULL, '2026-11-27 04:47:34.753846+00', '20000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_loss_pause_ratio_ppm', '950000', 'D82 卖家开启「亏损时暂停挂牌」时，加权净收入低于加权成本 × 该比例（95%）暂停', NULL, '2026-11-27 04:47:34.753846+00', '950000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('upstream_resume_ratio_ppm', '1020000', 'D82 加权净收入不低于最新成本 × 该比例（102%）且下一窗口仍满足时恢复', NULL, '2026-11-27 04:47:34.753846+00', '1020000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('buyer_invoice_enabled', 'false', 'D84 买家在线申请开票是否开放（开具仍由财务办理）；关闭时月度账单照常生成，买家通过站内信联系平台开票。默认关闭，待老板确认（买家开票口径待税务师）后打开', NULL, '2026-11-27 04:47:35.001148+00', 'false');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('po_payment_review_threshold', '50000000000', 'D33 单笔付款、到账登记超过该值（5 万元）需第二位财务（或超管）复核；D84 起单管理员模式下登记即生效，只在多人模式下生效', NULL, '2026-11-27 04:47:35.047687+00', '50000000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('suspect_review_min_amount', '500000000', '00 D84：有成交的疑似关联账户，成交金额达到该值（微元，500 元）才进待办；0 表示全部进待办', NULL, '2026-11-27 04:47:35.07126+00', '500000000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_enabled', 'true', '00 D74 内容安全总开关：开着时 chat / messages / responses 的输入与输出都检查；关掉要另一名超管复核', NULL, '2026-11-27 04:47:34.360013+00', 'true');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_fail_mode', '"closed_input_open_output"', '00 D74 第 8 条 审核服务出错或超时时的策略：closed_input_open_output（默认：输入拦截、输出放行并告警）/ closed（都拦）/ open（都放行，只告警）', NULL, '2026-11-27 04:47:34.360013+00', '"closed_input_open_output"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_input_timeout_ms', '2000', '00 D74 输入检查总超时（毫秒）：超时按失败策略处理', NULL, '2026-11-27 04:47:34.360013+00', '2000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_input_max_chars', '60000', '00 D74 第 4 条 单次请求未命中缓存部分的送检字数上限：超出时优先查最新的消息，计数到指标', NULL, '2026-11-27 04:47:34.360013+00', '60000');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_output_enabled', 'true', '00 D74 输出检查开关（流式与非流式）；关掉要另一名超管复核', NULL, '2026-11-27 04:47:34.360013+00', 'true');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_stream_first_chars', '150', '00 D74 第 5 条 流式输出首段送检字数', NULL, '2026-11-27 04:47:34.360013+00', '150');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_stream_segment_chars', '500', '00 D74 第 5 条 流式输出之后每段送检字数（加重叠不超过 2000）', NULL, '2026-11-27 04:47:34.360013+00', '500');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_stream_overlap_chars', '50', '00 D74 第 5 条 流式输出相邻两段的重叠字数（小于首段与每段）', NULL, '2026-11-27 04:47:34.360013+00', '50');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_final_timeout_ms', '1500', '00 D74 第 5 条 流式结束前同步检查最后一段的超时（毫秒）', NULL, '2026-11-27 04:47:34.360013+00', '1500');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_embed_check', 'false', '00 D74 第 3 条 向量与重排是否检查输入（不生成内容，默认关）', NULL, '2026-11-27 04:47:34.360013+00', 'false');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_image_policy', '"allow_unchecked"', '00 D74 第 3 条 请求里有图片或文件时：allow_unchecked（默认：只查文本，图片放行）/ reject（直接拒绝）', NULL, '2026-11-27 04:47:34.360013+00', '"allow_unchecked"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_qps_limit', '40', '00 D74 全平台每秒送检次数上限（低于服务商 50 QPS）；拿不到令牌按失败策略处理', NULL, '2026-11-27 04:47:34.360013+00', '40');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_repeat_window_hours', '24', '00 D74 第 12 条 重复命中统计窗口（小时）', NULL, '2026-11-27 04:47:34.360013+00', '24');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_repeat_max', '3', '00 D74 第 12 条 同一用户窗口内命中达到几次生成 L3 风控事件（须人工结论）', NULL, '2026-11-27 04:47:34.360013+00', '3');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_view_ttl_minutes', '30', '00 D74 第 11 条 查看正文审批通过后的有效期（分钟），期间申请人可看一次', NULL, '2026-11-27 04:47:34.360013+00', '30');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_body_max_kb', '64', '00 D74 第 10 条 命中留存正文（输入 + 截至命中的输出）上限（KB），超出截断', NULL, '2026-11-27 04:47:34.360013+00', '64');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_hit_meta_days', '365', '00 D74 第 10 条 命中处置元数据留存天数（不低于 190 天；正文固定 6 个月清除）', NULL, '2026-11-27 04:47:34.360013+00', '365');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_guard_mode', '"off"', '00 D74 第 16 条 阿里云 AI 安全护栏（第二层，按次收费）：off（默认：只用平台敏感词库）/ sample（按比例抽检，近期命中过的用户全量）/ always（全量）；未配置护栏时只能是 off', NULL, '2026-11-27 04:47:34.360013+00', '"off"');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_guard_sample_percent', '10', '00 D74 第 16 条 抽检模式下送护栏的请求比例（%，按请求 ID 的 HMAC 取模，可复现）', NULL, '2026-11-27 04:47:34.360013+00', '10');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_guard_watch_days', '7', '00 D74 第 16 条 近几天内有过命中记录的用户，护栏不是 off 时一律全量送检（0 = 不设重点用户）', NULL, '2026-11-27 04:47:34.360013+00', '7');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('content_safety_guard_price_per_10k', '15', '00 D74 第 16 条 护栏单价（元 / 万次），只用于管理端估算费用', NULL, '2026-11-27 04:47:34.360013+00', '15');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_sms', '{"enabled": false, "endpoint": "", "sign_name": "", "access_key_id": "", "credential_id": "", "template_code": "", "template_code_bind": "", "template_code_login": "", "template_code_reset": "", "template_code_register": ""}', '00 D78 短信（阿里云）：注册、验证码登录、找回密码。在「系统设置 › 渠道与站点」里配置；打开后优先于环境变量 ST_SMS_*，AccessKey Secret 加密另存', NULL, '2026-11-27 04:47:34.915636+00', '{"enabled": false, "endpoint": "", "sign_name": "", "access_key_id": "", "credential_id": "", "template_code": "", "template_code_bind": "", "template_code_login": "", "template_code_reset": "", "template_code_register": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('approval_single_admin', 'true', '00 D77 / A408 单管理员模式：开着时同一名员工可以自己发起、自己复核或审批（不再要求另一位员工 / 超管复核，关联组回避也放行），每次放行写审计；关掉恢复两人复核', NULL, '2026-11-27 04:47:34.629386+00', 'true');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_wechat_pay', '{"app_id": "", "mch_id": "", "enabled": false, "cert_serial": "", "notify_base": "", "public_key_id": ""}', '00 D78 微信支付：在「系统设置 › 渠道与站点」里配置；打开后优先于 ST_PAY_WECHAT_*，商户私钥、APIv3 密钥、微信支付公钥加密另存', NULL, '2026-11-27 04:47:34.650055+00', '{"app_id": "", "mch_id": "", "enabled": false, "cert_serial": "", "notify_base": "", "public_key_id": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_alipay', '{"app_id": "", "enabled": false, "gateway": "", "seller_id": "", "return_url": "", "notify_base": ""}', '00 D78 支付宝（证书模式）：在「系统设置 › 渠道与站点」里配置；打开后优先于 ST_PAY_ALIPAY_*，应用私钥与三张证书加密另存', NULL, '2026-11-27 04:47:34.650055+00', '{"app_id": "", "enabled": false, "gateway": "", "seller_id": "", "return_url": "", "notify_base": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_robots', '{"enabled": false, "alert_kind": "", "finance_kind": ""}', '00 D78 告警与员工通知机器人：Alertmanager 告警经 api 转发到这里配置的值班群 / 财务群机器人；机器人地址与加签密钥加密另存', NULL, '2026-11-27 04:47:34.650055+00', '{"enabled": false, "alert_kind": "", "finance_kind": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('site_info', '{"icp_no": "", "psb_no": "", "vats_no": "", "rules_url": "", "license_url": "", "complaint_contact": ""}', '00 D78 站点信息（页脚公示）：ICP 备案号、公安联网备案号、增值电信业务经营许可证号、营业执照亮照链接、投诉联系方式、规则中心链接；页脚运行时读取，web 构建参数 VITE_* 只作回落', NULL, '2026-11-27 04:47:34.650055+00', '{"icp_no": "", "psb_no": "", "vats_no": "", "rules_url": "", "license_url": "", "complaint_contact": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('agreement_clauses', '{"sensitive_pi": "【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。", "tax_reporting": "【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。", "content_safety": "【内容安全】为履行生成式人工智能服务提供者的内容管理义务，{{operator.name}}对你发送的请求内容和模型生成的内容进行内容安全检查：先由平台自有敏感词库在本地检查，必要时委托内容安全服务商（阿里云计算有限公司，阿里云 AI 安全护栏）检查。委托检查时只传送待检查的文本和你的账号标识的不可逆摘要（HMAC），不传送手机号、姓名等身份信息；服务商只为本次检查处理该内容。平台不保存请求和响应正文；内容未通过检查时，该次请求内容和截至中断时已生成的内容加密保存 6 个月，仅用于复核与依法处置，查看须经两名工作人员审批并留痕，期满删除（依法保全的除外），不用于争议裁决、模型训练或其他目的。", "ai_content_label": "【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。"}', '00 D71 协议补充条款文案：ai_content_label AI 生成内容标识条款（用户服务协议）、tax_reporting 涉税信息报送告知（卖家协议、隐私政策）、sensitive_pi 敏感个人信息说明（隐私政策）。协议正文用 {{clause.键名}} 引用，条款里可再用 {{operator.name}}。改动只影响之后登记的协议版本（已登记版本按登记时的快照渲染，文字不变）：要让改动生效须登记新版本协议并按平台规则办法第 12、13 条提前公示（7 日；涉及收费等 15 日），不得直接改了就生效；签署时的取值另有快照（agreement_render_params）', NULL, '2026-11-27 04:47:34.681862+00', '{"sensitive_pi": "【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。", "tax_reporting": "【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。", "ai_content_label": "【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。"}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('admin_modules', '{"cases": false, "accounting": false, "bank_files": false, "procurement": false, "account_links": false}', '管理端功能模块：打开的模块在侧栏所属分组常驻显示；关闭时收在「更多」中，有待办时仍显示。只影响菜单展示，不影响权限', NULL, '2026-11-27 04:47:34.686961+00', '{"cases": false, "accounting": false, "bank_files": false, "procurement": false, "account_links": false}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('pricing_featured_count', '6', '00 A417 实时价格页按近 24 小时成交量展示的模型数（另加运营标为精选的模型），1～24', NULL, '2026-11-27 04:47:34.705466+00', '6');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_moderation', '{"region": "", "enabled": false, "endpoint": "", "access_key_id": "", "credential_id": "", "service_input": "", "service_output": ""}', '00 D78 阿里云 AI 安全护栏接入：打开后优先于 ST_MODERATION_*（护栏模式仍在「风控 › 内容安全」切换，默认关闭）', NULL, '2026-11-27 04:47:34.915636+00', '{"region": "", "enabled": false, "endpoint": "", "access_key_id": "", "credential_id": "", "service_input": "", "service_output": ""}');
INSERT INTO system_settings (key, value, description, updated_by, updated_at, default_value) VALUES ('channel_email', '{"mode": "", "enabled": false, "endpoint": "", "smtp_host": "", "from_alias": "", "account_name": "", "access_key_id": "", "credential_id": ""}', '00 D78 邮件推送（阿里云）：打开后优先于 ST_EMAIL_*，AccessKey Secret 加密另存', NULL, '2026-11-27 04:47:34.915636+00', '{"mode": "", "enabled": false, "endpoint": "", "smtp_host": "", "from_alias": "", "account_name": "", "access_key_id": "", "credential_id": ""}');


--
-- Data for Name: trial_credit_grants; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: trust_appeal_events; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: trust_appeals; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: upstream_cost_changes; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: usage_daily; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: usage_events_raw; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: usage_hourly; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: usage_ingest_keys; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: usage_pending; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: user_watchlists; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: users; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_address_checks; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_baselines; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_probe_calls; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_questions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_reports; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: verification_self_tests; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: wallet_transactions; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: wallets; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Data for Name: webhook_deliveries; Type: TABLE DATA; Schema: -; Owner: -
--



--
-- Name: dispute_events_id_seq; Type: SEQUENCE SET; Schema: -; Owner: -
--

SELECT pg_catalog.setval('dispute_events_id_seq', 1, false);


--
-- Name: account_group_events account_group_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_group_events
    ADD CONSTRAINT account_group_events_pkey PRIMARY KEY (id);


--
-- Name: account_group_members account_group_members_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_pkey PRIMARY KEY (node_kind, node_id);


--
-- Name: account_group_state account_group_state_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_group_state
    ADD CONSTRAINT account_group_state_pkey PRIMARY KEY (id);


--
-- Name: account_group_trades account_group_trades_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_group_trades
    ADD CONSTRAINT account_group_trades_pkey PRIMARY KEY (usage_record_id);


--
-- Name: account_groups account_groups_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_groups
    ADD CONSTRAINT account_groups_pkey PRIMARY KEY (id);


--
-- Name: account_signal_exclusions account_signal_exclusions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_signal_exclusions
    ADD CONSTRAINT account_signal_exclusions_pkey PRIMARY KEY (signal_key);


--
-- Name: account_suspects account_suspects_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_suspects
    ADD CONSTRAINT account_suspects_pkey PRIMARY KEY (id);


--
-- Name: account_suspects account_suspects_status_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE account_suspects
    ADD CONSTRAINT account_suspects_status_check CHECK ((status = ANY (ARRAY[1, 2, 3, 4]))) NOT VALID;


--
-- Name: account_suspects account_suspects_user_a_user_b_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_suspects
    ADD CONSTRAINT account_suspects_user_a_user_b_key UNIQUE (user_a, user_b);


--
-- Name: acct_days acct_days_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_days
    ADD CONSTRAINT acct_days_pkey PRIMARY KEY (day);


--
-- Name: acct_month_exports acct_month_exports_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_month_exports
    ADD CONSTRAINT acct_month_exports_pkey PRIMARY KEY (month);


--
-- Name: acct_subjects acct_subjects_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_subjects
    ADD CONSTRAINT acct_subjects_pkey PRIMARY KEY (role);


--
-- Name: acct_voucher_lines acct_voucher_lines_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_voucher_lines
    ADD CONSTRAINT acct_voucher_lines_pkey PRIMARY KEY (id);


--
-- Name: acct_voucher_lines acct_voucher_lines_voucher_id_line_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_voucher_lines
    ADD CONSTRAINT acct_voucher_lines_voucher_id_line_no_key UNIQUE (voucher_id, line_no);


--
-- Name: acct_vouchers acct_vouchers_day_biz_type_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_vouchers
    ADD CONSTRAINT acct_vouchers_day_biz_type_key UNIQUE (day, biz_type);


--
-- Name: acct_vouchers acct_vouchers_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_vouchers
    ADD CONSTRAINT acct_vouchers_pkey PRIMARY KEY (id);


--
-- Name: adjustments adjustments_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY adjustments
    ADD CONSTRAINT adjustments_pkey PRIMARY KEY (id);


--
-- Name: agreement_render_params agreement_render_params_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_render_params
    ADD CONSTRAINT agreement_render_params_pkey PRIMARY KEY (sha256);


--
-- Name: agreement_signatures agreement_signatures_agreement_id_user_id_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_signatures
    ADD CONSTRAINT agreement_signatures_agreement_id_user_id_key UNIQUE (agreement_id, user_id);


--
-- Name: agreement_signatures agreement_signatures_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_signatures
    ADD CONSTRAINT agreement_signatures_pkey PRIMARY KEY (id);


--
-- Name: agreements agreements_kind_version_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreements
    ADD CONSTRAINT agreements_kind_version_key UNIQUE (kind, version);


--
-- Name: agreements agreements_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreements
    ADD CONSTRAINT agreements_pkey PRIMARY KEY (id);


--
-- Name: announcements announcements_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY announcements
    ADD CONSTRAINT announcements_pkey PRIMARY KEY (id);


--
-- Name: api_key_disclosure_acks api_key_disclosure_acks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_key_disclosure_acks
    ADD CONSTRAINT api_key_disclosure_acks_pkey PRIMARY KEY (id);


--
-- Name: api_key_disclosure_acks api_key_disclosure_acks_user_id_disclosure_code_disclosure__key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_key_disclosure_acks
    ADD CONSTRAINT api_key_disclosure_acks_user_id_disclosure_code_disclosure__key UNIQUE (user_id, disclosure_code, disclosure_version);


--
-- Name: api_keys api_keys_custom_routes_array; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE api_keys
    ADD CONSTRAINT api_keys_custom_routes_array CHECK (((custom_routes IS NULL) OR (jsonb_typeof(custom_routes) = 'array'::text))) NOT VALID;


--
-- Name: api_keys api_keys_ip_allowlist_len; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE api_keys
    ADD CONSTRAINT api_keys_ip_allowlist_len CHECK (((ip_allowlist IS NULL) OR ((cardinality(ip_allowlist) >= 1) AND (cardinality(ip_allowlist) <= 50)))) NOT VALID;


--
-- Name: api_keys api_keys_key_hash_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_key_hash_key UNIQUE (key_hash);


--
-- Name: api_keys api_keys_max_concurrency_range; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE api_keys
    ADD CONSTRAINT api_keys_max_concurrency_range CHECK (((max_concurrency >= 1) AND (max_concurrency <= 1000))) NOT VALID;


--
-- Name: api_keys api_keys_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);


--
-- Name: asset_probe_tasks asset_probe_tasks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_probe_tasks
    ADD CONSTRAINT asset_probe_tasks_pkey PRIMARY KEY (id);


--
-- Name: asset_versions asset_versions_asset_id_version_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_versions
    ADD CONSTRAINT asset_versions_asset_id_version_no_key UNIQUE (asset_id, version_no);


--
-- Name: asset_versions asset_versions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_versions
    ADD CONSTRAINT asset_versions_pkey PRIMARY KEY (id);


--
-- Name: assets assets_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_pkey PRIMARY KEY (id);


--
-- Name: audit_chain_roots audit_chain_roots_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY audit_chain_roots
    ADD CONSTRAINT audit_chain_roots_pkey PRIMARY KEY (day);


--
-- Name: audit_logs audit_logs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY audit_logs
    ADD CONSTRAINT audit_logs_pkey PRIMARY KEY (id);


--
-- Name: auto_actions auto_actions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_actions
    ADD CONSTRAINT auto_actions_pkey PRIMARY KEY (id);


--
-- Name: auto_breaker_trips auto_breaker_trips_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_breaker_trips
    ADD CONSTRAINT auto_breaker_trips_pkey PRIMARY KEY (breaker_group, day);


--
-- Name: auto_review_requests auto_review_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_review_requests
    ADD CONSTRAINT auto_review_requests_pkey PRIMARY KEY (id);


--
-- Name: auto_review_requests auto_review_requests_request_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_review_requests
    ADD CONSTRAINT auto_review_requests_request_no_key UNIQUE (request_no);


--
-- Name: auto_sample_runs auto_sample_runs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_sample_runs
    ADD CONSTRAINT auto_sample_runs_pkey PRIMARY KEY (week_start);


--
-- Name: bank_export_batches bank_export_batches_batch_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_batches
    ADD CONSTRAINT bank_export_batches_batch_no_key UNIQUE (batch_no);


--
-- Name: bank_export_batches bank_export_batches_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_batches
    ADD CONSTRAINT bank_export_batches_pkey PRIMARY KEY (id);


--
-- Name: bank_export_items bank_export_items_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_items
    ADD CONSTRAINT bank_export_items_pkey PRIMARY KEY (id);


--
-- Name: bank_import_rows bank_import_rows_import_id_line_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_import_rows
    ADD CONSTRAINT bank_import_rows_import_id_line_no_key UNIQUE (import_id, line_no);


--
-- Name: bank_import_rows bank_import_rows_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_import_rows
    ADD CONSTRAINT bank_import_rows_pkey PRIMARY KEY (id);


--
-- Name: bank_imports bank_imports_import_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_imports
    ADD CONSTRAINT bank_imports_import_no_key UNIQUE (import_no);


--
-- Name: bank_imports bank_imports_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_imports
    ADD CONSTRAINT bank_imports_pkey PRIMARY KEY (id);


--
-- Name: buyer_bill_runs buyer_bill_runs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_bill_runs
    ADD CONSTRAINT buyer_bill_runs_pkey PRIMARY KEY (month);


--
-- Name: buyer_bills buyer_bills_invoice_status_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE buyer_bills
    ADD CONSTRAINT buyer_bills_invoice_status_check CHECK (((invoice_status >= 0) AND (invoice_status <= 5))) NOT VALID;


--
-- Name: buyer_bills buyer_bills_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_bills
    ADD CONSTRAINT buyer_bills_pkey PRIMARY KEY (id);


--
-- Name: buyer_bills buyer_bills_user_id_month_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_bills
    ADD CONSTRAINT buyer_bills_user_id_month_key UNIQUE (user_id, month);


--
-- Name: buyer_webhooks buyer_webhooks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_webhooks
    ADD CONSTRAINT buyer_webhooks_pkey PRIMARY KEY (id);


--
-- Name: catalog_gap_sellers catalog_gap_sellers_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY catalog_gap_sellers
    ADD CONSTRAINT catalog_gap_sellers_pkey PRIMARY KEY (name, seller_id);


--
-- Name: catalog_gaps catalog_gaps_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY catalog_gaps
    ADD CONSTRAINT catalog_gaps_pkey PRIMARY KEY (name);


--
-- Name: channel_secrets channel_secrets_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY channel_secrets
    ADD CONSTRAINT channel_secrets_pkey PRIMARY KEY (channel, field);


--
-- Name: cloud_credentials cloud_credentials_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY cloud_credentials
    ADD CONSTRAINT cloud_credentials_pkey PRIMARY KEY (id);


--
-- Name: concentration_clearances concentration_clearances_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_clearances
    ADD CONSTRAINT concentration_clearances_pkey PRIMARY KEY (id);


--
-- Name: concentration_clearances concentration_clearances_source_source_id_buyer_id_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_clearances
    ADD CONSTRAINT concentration_clearances_source_source_id_buyer_id_key UNIQUE (source, source_id, buyer_id);


--
-- Name: concentration_whitelist concentration_whitelist_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_whitelist
    ADD CONSTRAINT concentration_whitelist_pkey PRIMARY KEY (id);


--
-- Name: contact_requests contact_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY contact_requests
    ADD CONSTRAINT contact_requests_pkey PRIMARY KEY (id);


--
-- Name: content_hit_view_requests content_hit_view_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hit_view_requests
    ADD CONSTRAINT content_hit_view_requests_pkey PRIMARY KEY (id);


--
-- Name: content_hits content_hits_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_pkey PRIMARY KEY (id);


--
-- Name: content_safety_words content_safety_words_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_safety_words
    ADD CONSTRAINT content_safety_words_pkey PRIMARY KEY (id);


--
-- Name: coupon_batches coupon_batches_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_batches
    ADD CONSTRAINT coupon_batches_pkey PRIMARY KEY (id);


--
-- Name: coupon_codes coupon_codes_batch_id_redeemed_by_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_codes
    ADD CONSTRAINT coupon_codes_batch_id_redeemed_by_key UNIQUE (batch_id, redeemed_by);


--
-- Name: coupon_codes coupon_codes_code_hash_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_codes
    ADD CONSTRAINT coupon_codes_code_hash_key UNIQUE (code_hash);


--
-- Name: coupon_codes coupon_codes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_codes
    ADD CONSTRAINT coupon_codes_pkey PRIMARY KEY (id);


--
-- Name: coupon_denials coupon_denials_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_denials
    ADD CONSTRAINT coupon_denials_pkey PRIMARY KEY (id);


--
-- Name: disclosure_versions disclosure_versions_code_version_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disclosure_versions
    ADD CONSTRAINT disclosure_versions_code_version_key UNIQUE (code, version);


--
-- Name: disclosure_versions disclosure_versions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disclosure_versions
    ADD CONSTRAINT disclosure_versions_pkey PRIMARY KEY (id);


--
-- Name: dispute_events dispute_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_events
    ADD CONSTRAINT dispute_events_pkey PRIMARY KEY (id);


--
-- Name: dispute_items dispute_items_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_items
    ADD CONSTRAINT dispute_items_pkey PRIMARY KEY (id);


--
-- Name: disputes disputes_dispute_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disputes
    ADD CONSTRAINT disputes_dispute_no_key UNIQUE (dispute_no);


--
-- Name: disputes disputes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disputes
    ADD CONSTRAINT disputes_pkey PRIMARY KEY (id);


--
-- Name: egress_denied_logs egress_denied_logs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY egress_denied_logs
    ADD CONSTRAINT egress_denied_logs_pkey PRIMARY KEY (id);


--
-- Name: egress_retired_routes egress_retired_routes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY egress_retired_routes
    ADD CONSTRAINT egress_retired_routes_pkey PRIMARY KEY (asset_id, rev);


--
-- Name: email_deliveries email_deliveries_message_id_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY email_deliveries
    ADD CONSTRAINT email_deliveries_message_id_key UNIQUE (message_id);


--
-- Name: email_deliveries email_deliveries_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY email_deliveries
    ADD CONSTRAINT email_deliveries_pkey PRIMARY KEY (id);


--
-- Name: email_dev_inbox email_dev_inbox_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY email_dev_inbox
    ADD CONSTRAINT email_dev_inbox_pkey PRIMARY KEY (id);


--
-- Name: engine_sync_tasks engine_sync_tasks_kind_object_id_object_version_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY engine_sync_tasks
    ADD CONSTRAINT engine_sync_tasks_kind_object_id_object_version_key UNIQUE (kind, object_id, object_version);


--
-- Name: engine_sync_tasks engine_sync_tasks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY engine_sync_tasks
    ADD CONSTRAINT engine_sync_tasks_pkey PRIMARY KEY (id);


--
-- Name: engine_user_keys engine_user_keys_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY engine_user_keys
    ADD CONSTRAINT engine_user_keys_pkey PRIMARY KEY (user_id);


--
-- Name: fee_rebates fee_rebates_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY fee_rebates
    ADD CONSTRAINT fee_rebates_pkey PRIMARY KEY (id);


--
-- Name: files files_key_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY files
    ADD CONSTRAINT files_key_key UNIQUE (key);


--
-- Name: files files_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY files
    ADD CONSTRAINT files_pkey PRIMARY KEY (id);


--
-- Name: gateway_blocklist gateway_blocklist_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY gateway_blocklist
    ADD CONSTRAINT gateway_blocklist_pkey PRIMARY KEY (id);


--
-- Name: gateway_rejections gateway_rejections_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY gateway_rejections
    ADD CONSTRAINT gateway_rejections_pkey PRIMARY KEY (id);


--
-- Name: identity_signals identity_signals_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_signals
    ADD CONSTRAINT identity_signals_pkey PRIMARY KEY (id);


--
-- Name: identity_signals identity_signals_user_id_kind_value_hash_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_signals
    ADD CONSTRAINT identity_signals_user_id_kind_value_hash_key UNIQUE (user_id, kind, value_hash);


--
-- Name: identity_verification_events identity_verification_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_verification_events
    ADD CONSTRAINT identity_verification_events_pkey PRIMARY KEY (id);


--
-- Name: identity_verifications identity_verifications_expire_reason_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE identity_verifications
    ADD CONSTRAINT identity_verifications_expire_reason_check CHECK ((expire_reason = ANY (ARRAY['changed'::text, 'id_expired'::text, 'audit_revoked'::text]))) NOT VALID;


--
-- Name: identity_verifications identity_verifications_manual_reason_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE identity_verifications
    ADD CONSTRAINT identity_verifications_manual_reason_check CHECK ((manual_reason = ANY (ARRAY['enterprise'::text, 'provider_not_called'::text, 'provider_failed'::text, 'related_hit'::text, 'auto_pass_off'::text, 'provider_unavailable'::text, 'operator_not_legal'::text]))) NOT VALID;


--
-- Name: identity_verifications identity_verifications_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_verifications
    ADD CONSTRAINT identity_verifications_pkey PRIMARY KEY (id);


--
-- Name: income_auto_transfer_rules income_auto_transfer_rules_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_auto_transfer_rules
    ADD CONSTRAINT income_auto_transfer_rules_pkey PRIMARY KEY (user_id);


--
-- Name: income_transfers income_transfers_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_pkey PRIMARY KEY (id);


--
-- Name: income_transfers income_transfers_transfer_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_transfer_no_key UNIQUE (transfer_no);


--
-- Name: income_transfers income_transfers_user_id_idempotency_key_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_user_id_idempotency_key_key UNIQUE (user_id, idempotency_key);


--
-- Name: init_import_requests init_import_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY init_import_requests
    ADD CONSTRAINT init_import_requests_pkey PRIMARY KEY (id);


--
-- Name: invoice_checks invoice_checks_outcome_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE invoice_checks
    ADD CONSTRAINT invoice_checks_outcome_check CHECK (((outcome >= 1) AND (outcome <= 7))) NOT VALID;


--
-- Name: invoice_checks invoice_checks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY invoice_checks
    ADD CONSTRAINT invoice_checks_pkey PRIMARY KEY (id);


--
-- Name: invoice_profiles invoice_profiles_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY invoice_profiles
    ADD CONSTRAINT invoice_profiles_pkey PRIMARY KEY (user_id);


--
-- Name: key_budget_scans key_budget_scans_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY key_budget_scans
    ADD CONSTRAINT key_budget_scans_pkey PRIMARY KEY (api_key_id);


--
-- Name: kyc_audits kyc_audits_handled_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE kyc_audits
    ADD CONSTRAINT kyc_audits_handled_check CHECK (((result IS NULL) OR (result = 4) OR ((handled_by IS NOT NULL) AND (handled_at IS NOT NULL)))) NOT VALID;


--
-- Name: kyc_audits kyc_audits_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY kyc_audits
    ADD CONSTRAINT kyc_audits_pkey PRIMARY KEY (verification_id);


--
-- Name: kyc_audits kyc_audits_result_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE kyc_audits
    ADD CONSTRAINT kyc_audits_result_check CHECK ((result = ANY (ARRAY[1, 2, 3, 4]))) NOT VALID;


--
-- Name: listing_audits listing_audits_handled_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE listing_audits
    ADD CONSTRAINT listing_audits_handled_chk CHECK (((result IS NULL) OR (handled_at IS NOT NULL))) NOT VALID;


--
-- Name: listing_audits listing_audits_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_audits
    ADD CONSTRAINT listing_audits_pkey PRIMARY KEY (review_id);


--
-- Name: listing_auto_retests listing_auto_retests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_auto_retests
    ADD CONSTRAINT listing_auto_retests_pkey PRIMARY KEY (listing_id);


--
-- Name: listing_metrics_history listing_metrics_history_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_metrics_history
    ADD CONSTRAINT listing_metrics_history_pkey PRIMARY KEY (listing_id, time_window, day);


--
-- Name: listing_metrics listing_metrics_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_metrics
    ADD CONSTRAINT listing_metrics_pkey PRIMARY KEY (listing_id, time_window);


--
-- Name: listing_overhead_stats listing_overhead_stats_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_overhead_stats
    ADD CONSTRAINT listing_overhead_stats_pkey PRIMARY KEY (listing_id);


--
-- Name: listing_pause_notes listing_pause_notes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_pause_notes
    ADD CONSTRAINT listing_pause_notes_pkey PRIMARY KEY (listing_id, paused_at);


--
-- Name: listing_price_rules listing_price_rules_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_price_rules
    ADD CONSTRAINT listing_price_rules_pkey PRIMARY KEY (listing_id);


--
-- Name: listing_prices listing_prices_no_overlap; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_prices
    ADD CONSTRAINT listing_prices_no_overlap EXCLUDE USING gist (listing_id WITH =, tstzrange(effective_from, effective_to, '[)'::text) WITH &&) WHERE ((canceled_at IS NULL));


--
-- Name: listing_prices listing_prices_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_prices
    ADD CONSTRAINT listing_prices_pkey PRIMARY KEY (id);


--
-- Name: listing_reviews listing_reviews_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_reviews
    ADD CONSTRAINT listing_reviews_pkey PRIMARY KEY (id);


--
-- Name: listing_route_daily listing_route_daily_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_route_daily
    ADD CONSTRAINT listing_route_daily_pkey PRIMARY KEY (listing_id, day);


--
-- Name: listing_stats_5m listing_stats_5m_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_stats_5m
    ADD CONSTRAINT listing_stats_5m_pkey PRIMARY KEY (listing_id, bucket_start);


--
-- Name: listing_trust_baselines listing_trust_baselines_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_trust_baselines
    ADD CONSTRAINT listing_trust_baselines_pkey PRIMARY KEY (listing_id);


--
-- Name: listings listings_data_policy_obj_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE listings
    ADD CONSTRAINT listings_data_policy_obj_chk CHECK (((data_policy IS NULL) OR (jsonb_typeof(data_policy) = 'object'::text))) NOT VALID;


--
-- Name: listings listings_data_policy_pending_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE listings
    ADD CONSTRAINT listings_data_policy_pending_chk CHECK (((data_policy_pending IS NULL) = (data_policy_effective_at IS NULL))) NOT VALID;


--
-- Name: listings listings_data_policy_pending_obj_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE listings
    ADD CONSTRAINT listings_data_policy_pending_obj_chk CHECK (((data_policy_pending IS NULL) OR (jsonb_typeof(data_policy_pending) = 'object'::text))) NOT VALID;


--
-- Name: listings listings_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_pkey PRIMARY KEY (id);


--
-- Name: listings listings_short_code_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_short_code_key UNIQUE (short_code);


--
-- Name: market_model_stats market_model_stats_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_model_stats
    ADD CONSTRAINT market_model_stats_pkey PRIMARY KEY (model_code);


--
-- Name: market_price_daily market_price_daily_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_price_daily
    ADD CONSTRAINT market_price_daily_pkey PRIMARY KEY (model_code, day);


--
-- Name: market_price_hourly market_price_hourly_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_price_hourly
    ADD CONSTRAINT market_price_hourly_pkey PRIMARY KEY (model_code, hour);


--
-- Name: messages messages_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY messages
    ADD CONSTRAINT messages_pkey PRIMARY KEY (id);


--
-- Name: models_catalog models_catalog_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY models_catalog
    ADD CONSTRAINT models_catalog_pkey PRIMARY KEY (model_code);


--
-- Name: notify_settings notify_settings_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY notify_settings
    ADD CONSTRAINT notify_settings_pkey PRIMARY KEY (user_id);


--
-- Name: official_endpoints official_endpoints_host_protocol_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY official_endpoints
    ADD CONSTRAINT official_endpoints_host_protocol_key UNIQUE (host, protocol);


--
-- Name: official_endpoints official_endpoints_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY official_endpoints
    ADD CONSTRAINT official_endpoints_pkey PRIMARY KEY (id);


--
-- Name: payout_accounts payout_accounts_channel_outcome_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE payout_accounts
    ADD CONSTRAINT payout_accounts_channel_outcome_check CHECK (((channel_outcome IS NULL) OR ((channel_outcome >= 1) AND (channel_outcome <= 4)))) NOT VALID;


--
-- Name: payout_accounts payout_accounts_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY payout_accounts
    ADD CONSTRAINT payout_accounts_pkey PRIMARY KEY (id);


--
-- Name: platform_accounts platform_accounts_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY platform_accounts
    ADD CONSTRAINT platform_accounts_pkey PRIMARY KEY (code);


--
-- Name: platform_ledgers platform_ledgers_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY platform_ledgers
    ADD CONSTRAINT platform_ledgers_pkey PRIMARY KEY (id);


--
-- Name: playground_keys playground_keys_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY playground_keys
    ADD CONSTRAINT playground_keys_pkey PRIMARY KEY (user_id);


--
-- Name: po_availability_checks po_availability_checks_outcome_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_availability_checks
    ADD CONSTRAINT po_availability_checks_outcome_check CHECK (((outcome >= 1) AND (outcome <= 7))) NOT VALID;


--
-- Name: po_availability_checks po_availability_checks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_availability_checks
    ADD CONSTRAINT po_availability_checks_pkey PRIMARY KEY (id);


--
-- Name: po_availability_checks po_availability_checks_po_id_period_from_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_availability_checks
    ADD CONSTRAINT po_availability_checks_po_id_period_from_key UNIQUE (po_id, period_from);


--
-- Name: po_deductions po_deductions_deduction_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_deduction_no_key UNIQUE (deduction_no);


--
-- Name: po_deductions po_deductions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_pkey PRIMARY KEY (id);


--
-- Name: po_deductions po_deductions_refund_rule_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_deductions
    ADD CONSTRAINT po_deductions_refund_rule_check CHECK (((rule = 6) = (refund_payment_id IS NOT NULL))) NOT VALID;


--
-- Name: po_deductions po_deductions_report_po_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_report_po_key UNIQUE (source_report_id, po_id);


--
-- Name: po_deductions po_deductions_rule_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_deductions
    ADD CONSTRAINT po_deductions_rule_check CHECK (((rule >= 1) AND (rule <= 6))) NOT VALID;


--
-- Name: po_deductions po_deductions_statement_rule_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_deductions
    ADD CONSTRAINT po_deductions_statement_rule_check CHECK (((rule = 5) = (statement_id IS NOT NULL))) NOT VALID;


--
-- Name: po_events po_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_events
    ADD CONSTRAINT po_events_pkey PRIMARY KEY (id);


--
-- Name: po_grade_reviews po_grade_reviews_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_grade_reviews
    ADD CONSTRAINT po_grade_reviews_pkey PRIMARY KEY (id);


--
-- Name: po_hold_consumed po_hold_consumed_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed
    ADD CONSTRAINT po_hold_consumed_pkey PRIMARY KEY (entry_id);


--
-- Name: po_hold_consumed_review po_hold_consumed_review_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed_review
    ADD CONSTRAINT po_hold_consumed_review_pkey PRIMARY KEY (recovery_ledger_id);


--
-- Name: po_ledger po_ledger_kind_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_ledger
    ADD CONSTRAINT po_ledger_kind_check CHECK (((kind >= 1) AND (kind <= 16))) NOT VALID;


--
-- Name: po_ledger po_ledger_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_ledger
    ADD CONSTRAINT po_ledger_pkey PRIMARY KEY (id);


--
-- Name: po_payments po_payments_kind_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_payments
    ADD CONSTRAINT po_payments_kind_check CHECK (((kind >= 1) AND (kind <= 6))) NOT VALID;


--
-- Name: po_payments po_payments_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_payments
    ADD CONSTRAINT po_payments_pkey PRIMARY KEY (id);


--
-- Name: po_payments po_payments_po_id_kind_batch_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_payments
    ADD CONSTRAINT po_payments_po_id_kind_batch_no_key UNIQUE (po_id, kind, batch_no);


--
-- Name: po_recovery_ledger po_recovery_ledger_kind_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_recovery_ledger
    ADD CONSTRAINT po_recovery_ledger_kind_check CHECK (((kind >= 1) AND (kind <= 6))) NOT VALID;


--
-- Name: po_recovery_ledger po_recovery_ledger_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_recovery_ledger
    ADD CONSTRAINT po_recovery_ledger_pkey PRIMARY KEY (id);


--
-- Name: po_renewals po_renewals_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_renewals
    ADD CONSTRAINT po_renewals_pkey PRIMARY KEY (po_id);


--
-- Name: po_sale_price_requests po_sale_price_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_sale_price_requests
    ADD CONSTRAINT po_sale_price_requests_pkey PRIMARY KEY (id);


--
-- Name: po_statements po_statements_invoice_tax_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_invoice_tax_check CHECK (((invoice_tax IS NULL) OR (invoice_tax >= 0))) NOT VALID;


--
-- Name: po_statements po_statements_invoice_verify_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_invoice_verify_check CHECK (((invoice_verify_status IS NULL) OR ((invoice_verify_status >= 1) AND (invoice_verify_status <= 6)))) NOT VALID;


--
-- Name: po_statements po_statements_opening_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_opening_check CHECK ((opening >= 0)) NOT VALID;


--
-- Name: po_statements po_statements_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_pkey PRIMARY KEY (id);


--
-- Name: po_statements po_statements_recovery_credit_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_recovery_credit_check CHECK ((recovery_credit >= 0)) NOT VALID;


--
-- Name: po_statements po_statements_rounding_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_rounding_check CHECK (((rounding > '-10000'::integer) AND (rounding < 10000))) NOT VALID;


--
-- Name: po_statements po_statements_statement_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_statement_no_key UNIQUE (statement_no);


--
-- Name: po_statements po_statements_to_recovery_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_statements
    ADD CONSTRAINT po_statements_to_recovery_check CHECK (((to_recovery >= 0) AND ((to_recovery % (10000)::bigint) = 0))) NOT VALID;


--
-- Name: po_stmt_claims po_stmt_claims_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_stmt_claims
    ADD CONSTRAINT po_stmt_claims_pkey PRIMARY KEY (ledger_id);


--
-- Name: po_supplier_invoices po_supplier_invoices_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_pkey PRIMARY KEY (id);


--
-- Name: po_supplier_invoices po_supplier_invoices_verify_status_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_verify_status_check CHECK (((verify_status >= 1) AND (verify_status <= 6))) NOT VALID;


--
-- Name: project_billed_seq project_billed_seq_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY project_billed_seq
    ADD CONSTRAINT project_billed_seq_pkey PRIMARY KEY (project_id);


--
-- Name: project_budget_scans project_budget_scans_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY project_budget_scans
    ADD CONSTRAINT project_budget_scans_pkey PRIMARY KEY (project_id);


--
-- Name: projects projects_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY projects
    ADD CONSTRAINT projects_pkey PRIMARY KEY (id);


--
-- Name: purchase_order_items purchase_order_items_discount_ppm_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_discount_ppm_check CHECK (((discount_ppm IS NULL) OR ((discount_ppm >= 1) AND (discount_ppm <= 1000000)))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_pkey PRIMARY KEY (id);


--
-- Name: purchase_order_items purchase_order_items_po_id_asset_id_model_code_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_po_id_asset_id_model_code_key UNIQUE (po_id, asset_id, model_code);


--
-- Name: purchase_order_items purchase_order_items_price_mode_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_price_mode_check CHECK ((price_mode = ANY (ARRAY[1, 2]))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_ref_cache_read_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_ref_cache_read_check CHECK (((ref_cache_read IS NULL) OR (ref_cache_read >= 0))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_ref_cache_write_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_ref_cache_write_check CHECK (((ref_cache_write IS NULL) OR (ref_cache_write >= 0))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_ref_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_ref_chk CHECK (((price_mode = 1) OR ((discount_ppm IS NOT NULL) AND (ref_in IS NOT NULL) AND (ref_out IS NOT NULL)))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_ref_in_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_ref_in_check CHECK (((ref_in IS NULL) OR (ref_in >= 0))) NOT VALID;


--
-- Name: purchase_order_items purchase_order_items_ref_out_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_order_items
    ADD CONSTRAINT purchase_order_items_ref_out_check CHECK (((ref_out IS NULL) OR (ref_out >= 0))) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deduction_total_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deduction_total_check CHECK ((deduction_total >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deposit_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deposit_chk CHECK (((deposit_used + deposit_refunded) <= deposit_received)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deposit_received_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deposit_received_check CHECK ((deposit_received >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deposit_refunded_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deposit_refunded_check CHECK ((deposit_refunded >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deposit_required_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deposit_required_check CHECK (((deposit_required >= 0) AND ((deposit_required % (10000)::bigint) = 0))) NOT VALID;


--
-- Name: purchase_orders purchase_orders_deposit_used_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_deposit_used_check CHECK ((deposit_used >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_payable_deducted_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_payable_deducted_check CHECK ((payable_deducted >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_pkey PRIMARY KEY (id);


--
-- Name: purchase_orders purchase_orders_po_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_po_no_key UNIQUE (po_no);


--
-- Name: purchase_orders purchase_orders_quality_rules_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_quality_rules_check CHECK ((jsonb_typeof(quality_rules) = 'object'::text)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_refund_overdue_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_refund_overdue_check CHECK ((refund_overdue >= 0)) NOT VALID;


--
-- Name: purchase_orders purchase_orders_stmt_opening_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE purchase_orders
    ADD CONSTRAINT purchase_orders_stmt_opening_check CHECK ((stmt_opening >= 0)) NOT VALID;


--
-- Name: recharge_order_handoffs recharge_order_handoffs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_order_handoffs
    ADD CONSTRAINT recharge_order_handoffs_pkey PRIMARY KEY (id);


--
-- Name: recharge_orders recharge_orders_order_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_orders
    ADD CONSTRAINT recharge_orders_order_no_key UNIQUE (order_no);


--
-- Name: recharge_orders recharge_orders_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_orders
    ADD CONSTRAINT recharge_orders_pkey PRIMARY KEY (id);


--
-- Name: recharge_refunds recharge_refunds_disputed_at_settle_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE recharge_refunds
    ADD CONSTRAINT recharge_refunds_disputed_at_settle_check CHECK (((disputed_at_settle IS NULL) OR (disputed_at_settle >= 0))) NOT VALID;


--
-- Name: recharge_refunds recharge_refunds_held_amount_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE recharge_refunds
    ADD CONSTRAINT recharge_refunds_held_amount_check CHECK (((held_amount >= 0) AND ((held_amount % (10000)::bigint) = 0) AND (held_amount <= requested_amount))) NOT VALID;


--
-- Name: recharge_refunds recharge_refunds_keep_keys_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE recharge_refunds
    ADD CONSTRAINT recharge_refunds_keep_keys_check CHECK ((keys_paused OR ((held_amount > 0) AND (hold_ref_id IS NOT NULL)))) NOT VALID;


--
-- Name: recharge_refunds recharge_refunds_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_refunds
    ADD CONSTRAINT recharge_refunds_pkey PRIMARY KEY (id);


--
-- Name: recharge_refunds recharge_refunds_refund_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_refunds
    ADD CONSTRAINT recharge_refunds_refund_no_key UNIQUE (refund_no);


--
-- Name: recharge_returns recharge_returns_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_returns
    ADD CONSTRAINT recharge_returns_pkey PRIMARY KEY (id);


--
-- Name: recharge_returns recharge_returns_return_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_returns
    ADD CONSTRAINT recharge_returns_return_no_key UNIQUE (return_no);


--
-- Name: reconcile_diffs reconcile_diffs_litellm_call_id_kind_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_diffs
    ADD CONSTRAINT reconcile_diffs_litellm_call_id_kind_key UNIQUE (litellm_call_id, kind);


--
-- Name: reconcile_diffs reconcile_diffs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_diffs
    ADD CONSTRAINT reconcile_diffs_pkey PRIMARY KEY (id);


--
-- Name: reconcile_listing_gaps reconcile_listing_gaps_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_listing_gaps
    ADD CONSTRAINT reconcile_listing_gaps_pkey PRIMARY KEY (listing_id, day);


--
-- Name: reconcile_runs reconcile_runs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_runs
    ADD CONSTRAINT reconcile_runs_pkey PRIMARY KEY (id);


--
-- Name: referral_rewards referral_rewards_invitee_id_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY referral_rewards
    ADD CONSTRAINT referral_rewards_invitee_id_key UNIQUE (invitee_id);


--
-- Name: referral_rewards referral_rewards_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY referral_rewards
    ADD CONSTRAINT referral_rewards_pkey PRIMARY KEY (id);


--
-- Name: related_party_links related_party_links_buyer_id_seller_id_signal_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY related_party_links
    ADD CONSTRAINT related_party_links_buyer_id_seller_id_signal_key UNIQUE (buyer_id, seller_id, signal);


--
-- Name: related_party_links related_party_links_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY related_party_links
    ADD CONSTRAINT related_party_links_pkey PRIMARY KEY (id);


--
-- Name: request_meters request_meters_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY request_meters
    ADD CONSTRAINT request_meters_pkey PRIMARY KEY (request_id, created_at);


--
-- Name: risk_events risk_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY risk_events
    ADD CONSTRAINT risk_events_pkey PRIMARY KEY (id);


--
-- Name: routing_prefs routing_prefs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY routing_prefs
    ADD CONSTRAINT routing_prefs_pkey PRIMARY KEY (user_id);


--
-- Name: seller_balances seller_balances_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_balances
    ADD CONSTRAINT seller_balances_pkey PRIMARY KEY (seller_id);


--
-- Name: seller_case_holds seller_case_holds_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_case_holds
    ADD CONSTRAINT seller_case_holds_pkey PRIMARY KEY (case_id, entry_id);


--
-- Name: seller_case_reviews seller_case_reviews_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_case_reviews
    ADD CONSTRAINT seller_case_reviews_pkey PRIMARY KEY (id);


--
-- Name: seller_cases seller_cases_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_cases
    ADD CONSTRAINT seller_cases_pkey PRIMARY KEY (id);


--
-- Name: seller_grade_history seller_grade_history_formula_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE seller_grade_history
    ADD CONSTRAINT seller_grade_history_formula_check CHECK (((formula_grade >= 1) AND (formula_grade <= 4))) NOT VALID;


--
-- Name: seller_grade_history seller_grade_history_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_history
    ADD CONSTRAINT seller_grade_history_pkey PRIMARY KEY (seller_id, grade_day);


--
-- Name: seller_grade_overrides seller_grade_overrides_override_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_override_no_key UNIQUE (override_no);


--
-- Name: seller_grade_overrides seller_grade_overrides_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_pkey PRIMARY KEY (id);


--
-- Name: seller_grade_runs seller_grade_runs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_runs
    ADD CONSTRAINT seller_grade_runs_pkey PRIMARY KEY (grade_day);


--
-- Name: seller_grades seller_grades_formula_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE seller_grades
    ADD CONSTRAINT seller_grades_formula_check CHECK (((formula_grade >= 1) AND (formula_grade <= 4))) NOT VALID;


--
-- Name: seller_grades seller_grades_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grades
    ADD CONSTRAINT seller_grades_pkey PRIMARY KEY (seller_id);


--
-- Name: seller_invoice_checks seller_invoice_checks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_invoice_checks
    ADD CONSTRAINT seller_invoice_checks_pkey PRIMARY KEY (id);


--
-- Name: seller_invoices seller_invoices_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_invoices
    ADD CONSTRAINT seller_invoices_pkey PRIMARY KEY (id);


--
-- Name: seller_invoices seller_invoices_tax_chk; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE seller_invoices
    ADD CONSTRAINT seller_invoices_tax_chk CHECK (((tax_amount IS NULL) OR ((tax_amount >= 0) AND (tax_amount < amount)))) NOT VALID;


--
-- Name: seller_invoices seller_invoices_verify_outcome_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE seller_invoices
    ADD CONSTRAINT seller_invoices_verify_outcome_check CHECK (((verify_outcome IS NULL) OR ((verify_outcome >= 1) AND (verify_outcome <= 7)))) NOT VALID;


--
-- Name: seller_ledgers seller_ledgers_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_ledgers
    ADD CONSTRAINT seller_ledgers_pkey PRIMARY KEY (id);


--
-- Name: seller_profile_change_requests seller_profile_change_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_profile_change_requests
    ADD CONSTRAINT seller_profile_change_requests_pkey PRIMARY KEY (id);


--
-- Name: seller_profiles seller_profiles_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_profiles
    ADD CONSTRAINT seller_profiles_pkey PRIMARY KEY (user_id);


--
-- Name: seller_settle_prefs seller_settle_prefs_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_settle_prefs
    ADD CONSTRAINT seller_settle_prefs_pkey PRIMARY KEY (seller_id);


--
-- Name: sensitive_pi_consents sensitive_pi_consents_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY sensitive_pi_consents
    ADD CONSTRAINT sensitive_pi_consents_pkey PRIMARY KEY (id);


--
-- Name: service_fee_rules service_fee_rules_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY service_fee_rules
    ADD CONSTRAINT service_fee_rules_pkey PRIMARY KEY (id);


--
-- Name: service_fee_rules service_fee_rules_scope_scope_id_tstzrange_excl; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY service_fee_rules
    ADD CONSTRAINT service_fee_rules_scope_scope_id_tstzrange_excl EXCLUDE USING gist (scope WITH =, scope_id WITH =, tstzrange(effective_from, effective_to, '[)'::text) WITH &&) WHERE ((status = 2));


--
-- Name: setting_change_requests setting_change_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY setting_change_requests
    ADD CONSTRAINT setting_change_requests_pkey PRIMARY KEY (id);


--
-- Name: settlement_entries settlement_entries_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entries
    ADD CONSTRAINT settlement_entries_pkey PRIMARY KEY (id);


--
-- Name: settlement_entry_actions settlement_entry_actions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entry_actions
    ADD CONSTRAINT settlement_entry_actions_pkey PRIMARY KEY (id);


--
-- Name: settlement_requests settlement_requests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_requests
    ADD CONSTRAINT settlement_requests_pkey PRIMARY KEY (id);


--
-- Name: settlement_requests settlement_requests_request_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_requests
    ADD CONSTRAINT settlement_requests_request_no_key UNIQUE (request_no);


--
-- Name: settlement_reversal_splits settlement_reversal_splits_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_reversal_splits
    ADD CONSTRAINT settlement_reversal_splits_pkey PRIMARY KEY (entry_id);


--
-- Name: staff_identities staff_identities_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_identities
    ADD CONSTRAINT staff_identities_pkey PRIMARY KEY (staff_id);


--
-- Name: staff_notifications staff_notifications_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_notifications
    ADD CONSTRAINT staff_notifications_pkey PRIMARY KEY (id);


--
-- Name: staff_notifications staff_notifications_staff_id_dedupe_key_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_notifications
    ADD CONSTRAINT staff_notifications_staff_id_dedupe_key_key UNIQUE (staff_id, dedupe_key);


--
-- Name: staff staff_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff
    ADD CONSTRAINT staff_pkey PRIMARY KEY (id);


--
-- Name: staff_todo_marks staff_todo_marks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_todo_marks
    ADD CONSTRAINT staff_todo_marks_pkey PRIMARY KEY (staff_id, todo_type);


--
-- Name: staff staff_username_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff
    ADD CONSTRAINT staff_username_key UNIQUE (username);


--
-- Name: statement_concentration_reviews statement_concentration_reviews_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_concentration_reviews
    ADD CONSTRAINT statement_concentration_reviews_pkey PRIMARY KEY (id);


--
-- Name: statement_late_disputes statement_late_disputes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_late_disputes
    ADD CONSTRAINT statement_late_disputes_pkey PRIMARY KEY (id);


--
-- Name: statements statements_after_lock_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE statements
    ADD CONSTRAINT statements_after_lock_check CHECK (((after_lock IS NULL) OR (after_lock = ANY (ARRAY[0, 1, 2])))) NOT VALID;


--
-- Name: statements statements_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statements
    ADD CONSTRAINT statements_pkey PRIMARY KEY (id);


--
-- Name: statements statements_statement_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statements
    ADD CONSTRAINT statements_statement_no_key UNIQUE (statement_no);


--
-- Name: status_incident_updates status_incident_updates_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY status_incident_updates
    ADD CONSTRAINT status_incident_updates_pkey PRIMARY KEY (id);


--
-- Name: status_incidents status_incidents_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY status_incidents
    ADD CONSTRAINT status_incidents_pkey PRIMARY KEY (id);


--
-- Name: supplier_app_events supplier_app_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_app_events
    ADD CONSTRAINT supplier_app_events_pkey PRIMARY KEY (id);


--
-- Name: supplier_applications supplier_applications_app_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_applications
    ADD CONSTRAINT supplier_applications_app_no_key UNIQUE (app_no);


--
-- Name: supplier_applications supplier_applications_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_applications
    ADD CONSTRAINT supplier_applications_pkey PRIMARY KEY (id);


--
-- Name: supplier_platforms supplier_platforms_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_platforms
    ADD CONSTRAINT supplier_platforms_pkey PRIMARY KEY (id);


--
-- Name: supplier_profiles supplier_profiles_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_profiles
    ADD CONSTRAINT supplier_profiles_pkey PRIMARY KEY (user_id);


--
-- Name: system_settings system_settings_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY system_settings
    ADD CONSTRAINT system_settings_pkey PRIMARY KEY (key);


--
-- Name: trial_credit_grants trial_credit_grants_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trial_credit_grants
    ADD CONSTRAINT trial_credit_grants_pkey PRIMARY KEY (user_id);


--
-- Name: trust_appeal_events trust_appeal_events_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeal_events
    ADD CONSTRAINT trust_appeal_events_pkey PRIMARY KEY (id);


--
-- Name: trust_appeals trust_appeals_appeal_no_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_appeal_no_key UNIQUE (appeal_no);


--
-- Name: trust_appeals trust_appeals_decided_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE trust_appeals
    ADD CONSTRAINT trust_appeals_decided_check CHECK (((status <> ALL (ARRAY[2, 3])) OR ((decision_basis IS NOT NULL) AND (decided_at IS NOT NULL)))) NOT VALID;


--
-- Name: trust_appeals trust_appeals_maintain_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE trust_appeals
    ADD CONSTRAINT trust_appeals_maintain_check CHECK (((status <> 7) OR ((decision_basis IS NOT NULL) AND (arbiter_id IS NOT NULL) AND (decided_at IS NOT NULL)))) NOT VALID;


--
-- Name: trust_appeals trust_appeals_period_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE trust_appeals
    ADD CONSTRAINT trust_appeals_period_check CHECK (((exclude_from IS NULL) OR ((status = 2) AND (exclude_to > exclude_from) AND ((exclude_to - exclude_from) <= '7 days'::interval)))) NOT VALID;


--
-- Name: trust_appeals trust_appeals_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_pkey PRIMARY KEY (id);


--
-- Name: trust_appeals trust_appeals_review_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE trust_appeals
    ADD CONSTRAINT trust_appeals_review_check CHECK (((status <> 6) OR ((proposal IS NOT NULL) AND (proposer_id IS NOT NULL)))) NOT VALID;


--
-- Name: trust_appeals trust_appeals_status_check; Type: CHECK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE trust_appeals
    ADD CONSTRAINT trust_appeals_status_check CHECK (((status >= 1) AND (status <= 7))) NOT VALID;


--
-- Name: upstream_cost_changes upstream_cost_changes_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY upstream_cost_changes
    ADD CONSTRAINT upstream_cost_changes_pkey PRIMARY KEY (id);


--
-- Name: usage_daily usage_daily_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_daily
    ADD CONSTRAINT usage_daily_pkey PRIMARY KEY (day, user_id, api_key_id, listing_id, model_code);


--
-- Name: usage_events_raw usage_events_raw_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_events_raw
    ADD CONSTRAINT usage_events_raw_pkey PRIMARY KEY (id);


--
-- Name: usage_hourly usage_hourly_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_hourly
    ADD CONSTRAINT usage_hourly_pkey PRIMARY KEY (bucket_start, user_id, api_key_id, listing_id, model_code);


--
-- Name: usage_ingest_keys usage_ingest_keys_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_ingest_keys
    ADD CONSTRAINT usage_ingest_keys_pkey PRIMARY KEY (litellm_call_id);


--
-- Name: usage_pending usage_pending_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_pending
    ADD CONSTRAINT usage_pending_pkey PRIMARY KEY (call_id);


--
-- Name: usage_records usage_records_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY usage_records
    ADD CONSTRAINT usage_records_pkey PRIMARY KEY (id, request_time);


--
-- Name: user_watchlists user_watchlists_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY user_watchlists
    ADD CONSTRAINT user_watchlists_pkey PRIMARY KEY (user_id);


--
-- Name: users users_phone_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY users
    ADD CONSTRAINT users_phone_key UNIQUE (phone);


--
-- Name: users users_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);


--
-- Name: verification_address_checks verification_address_checks_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_address_checks
    ADD CONSTRAINT verification_address_checks_pkey PRIMARY KEY (asset_id);


--
-- Name: verification_baselines verification_baselines_model_code_version_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_baselines
    ADD CONSTRAINT verification_baselines_model_code_version_key UNIQUE (model_code, version);


--
-- Name: verification_baselines verification_baselines_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_baselines
    ADD CONSTRAINT verification_baselines_pkey PRIMARY KEY (id);


--
-- Name: verification_probe_calls verification_probe_calls_call_id_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_probe_calls
    ADD CONSTRAINT verification_probe_calls_call_id_key UNIQUE (call_id);


--
-- Name: verification_probe_calls verification_probe_calls_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_probe_calls
    ADD CONSTRAINT verification_probe_calls_pkey PRIMARY KEY (id);


--
-- Name: verification_questions verification_questions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_questions
    ADD CONSTRAINT verification_questions_pkey PRIMARY KEY (id);


--
-- Name: verification_reports verification_reports_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_reports
    ADD CONSTRAINT verification_reports_pkey PRIMARY KEY (id);


--
-- Name: verification_self_tests verification_self_tests_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_self_tests
    ADD CONSTRAINT verification_self_tests_pkey PRIMARY KEY (id);


--
-- Name: wallet_transactions wallet_transactions_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY wallet_transactions
    ADD CONSTRAINT wallet_transactions_pkey PRIMARY KEY (id);


--
-- Name: wallets wallets_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY wallets
    ADD CONSTRAINT wallets_pkey PRIMARY KEY (user_id);


--
-- Name: webhook_deliveries webhook_deliveries_pkey; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_pkey PRIMARY KEY (id);


--
-- Name: webhook_deliveries webhook_deliveries_webhook_id_event_key_key; Type: CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_webhook_id_event_key_key UNIQUE (webhook_id, event_key);


--
-- Name: account_group_events_group_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_group_events_group_idx ON account_group_events USING btree (group_id, created_at);


--
-- Name: account_group_members_group_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_group_members_group_idx ON account_group_members USING btree (group_id);


--
-- Name: account_group_members_joined_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_group_members_joined_idx ON account_group_members USING btree (joined_at);


--
-- Name: account_group_trades_entry_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_group_trades_entry_idx ON account_group_trades USING btree (entry_id);


--
-- Name: account_group_trades_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_group_trades_seller_idx ON account_group_trades USING btree (seller_id, created_at);


--
-- Name: account_groups_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_groups_status_idx ON account_groups USING btree (status, updated_at DESC);


--
-- Name: account_suspects_b_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_suspects_b_idx ON account_suspects USING btree (user_b);


--
-- Name: account_suspects_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX account_suspects_status_idx ON account_suspects USING btree (status, detected_at DESC);


--
-- Name: acct_subjects_code_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX acct_subjects_code_uq ON acct_subjects USING btree (code);


--
-- Name: acct_voucher_lines_role_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX acct_voucher_lines_role_idx ON acct_voucher_lines USING btree (role, voucher_id);


--
-- Name: adjustments_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX adjustments_status_idx ON adjustments USING btree (status, created_at);


--
-- Name: adjustments_target_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX adjustments_target_idx ON adjustments USING btree (target_type, target_id);


--
-- Name: agreement_signatures_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX agreement_signatures_user_idx ON agreement_signatures USING btree (user_id);


--
-- Name: announcements_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX announcements_status_idx ON announcements USING btree (status, publish_at DESC);


--
-- Name: api_key_disclosure_acks_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX api_key_disclosure_acks_user_idx ON api_key_disclosure_acks USING btree (user_id);


--
-- Name: api_keys_project_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX api_keys_project_idx ON api_keys USING btree (project_id) WHERE (project_id IS NOT NULL);


--
-- Name: api_keys_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX api_keys_user_idx ON api_keys USING btree (user_id);


--
-- Name: asset_probe_tasks_asset_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX asset_probe_tasks_asset_idx ON asset_probe_tasks USING btree (asset_id, created_at DESC);


--
-- Name: asset_probe_tasks_queue_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX asset_probe_tasks_queue_idx ON asset_probe_tasks USING btree (status, created_at) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: assets_endpoint_key_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX assets_endpoint_key_uq ON assets USING btree (base_host, api_key_fingerprint) WHERE (deleted_at IS NULL);


--
-- Name: assets_host_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX assets_host_idx ON assets USING btree (base_host);


--
-- Name: assets_platform_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX assets_platform_idx ON assets USING btree (platform_id) WHERE ((platform_id IS NOT NULL) AND (deleted_at IS NULL));


--
-- Name: assets_proxy_route_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX assets_proxy_route_idx ON assets USING btree (id) WHERE ((deleted_at IS NULL) AND ((proxy_sealed IS NOT NULL) OR (pending_kind IS NOT NULL)));


--
-- Name: assets_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX assets_seller_idx ON assets USING btree (seller_id);


--
-- Name: assets_sync_due_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX assets_sync_due_idx ON assets USING btree (sync_next_at) WHERE ((platform_id IS NOT NULL) AND (deleted_at IS NULL));


--
-- Name: audit_logs_actor_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX audit_logs_actor_idx ON audit_logs USING btree (actor_type, actor_id, created_at DESC);


--
-- Name: audit_logs_auto_rule_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX audit_logs_auto_rule_idx ON audit_logs USING btree (auto_rule, created_at DESC) WHERE (auto_rule IS NOT NULL);


--
-- Name: audit_logs_chain_seq_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX audit_logs_chain_seq_uq ON audit_logs USING btree (chain_seq) WHERE (chain_seq IS NOT NULL);


--
-- Name: audit_logs_object_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX audit_logs_object_idx ON audit_logs USING btree (object_type, object_id, created_at DESC);


--
-- Name: audit_logs_sealed_at_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX audit_logs_sealed_at_idx ON audit_logs USING btree (sealed_at) WHERE (sealed_at IS NOT NULL);


--
-- Name: audit_logs_unsealed_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX audit_logs_unsealed_idx ON audit_logs USING btree (created_at, id) WHERE (hash IS NULL);


--
-- Name: auto_actions_breaker_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_breaker_idx ON auto_actions USING btree (breaker_group, created_at) WHERE ((breaker_group IS NOT NULL) AND (outcome = 1));


--
-- Name: auto_actions_fund_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_fund_idx ON auto_actions USING btree (created_at) WHERE (fund AND (outcome = 1));


--
-- Name: auto_actions_object_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_object_idx ON auto_actions USING btree (object_type, object_id, created_at DESC);


--
-- Name: auto_actions_repeat_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_repeat_idx ON auto_actions USING btree (rule, repeat_key, created_at DESC) WHERE (outcome = 1);


--
-- Name: auto_actions_sample_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_sample_idx ON auto_actions USING btree (sampled_at) WHERE ((sampled_at IS NOT NULL) AND (checked_at IS NULL));


--
-- Name: auto_actions_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_actions_user_idx ON auto_actions USING btree (user_id, created_at DESC) WHERE (user_id IS NOT NULL);


--
-- Name: auto_review_requests_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX auto_review_requests_open_uq ON auto_review_requests USING btree (user_id, object_type, object_id) WHERE (status = 1);


--
-- Name: auto_review_requests_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_review_requests_status_idx ON auto_review_requests USING btree (status, created_at);


--
-- Name: auto_review_requests_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX auto_review_requests_user_idx ON auto_review_requests USING btree (user_id, created_at DESC);


--
-- Name: bank_export_batches_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX bank_export_batches_status_idx ON bank_export_batches USING btree (status, created_at DESC);


--
-- Name: bank_export_items_active_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX bank_export_items_active_uq ON bank_export_items USING btree (source_type, source_id) WHERE active;


--
-- Name: bank_export_items_batch_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX bank_export_items_batch_idx ON bank_export_items USING btree (batch_id, seq);


--
-- Name: bank_import_rows_block_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX bank_import_rows_block_idx ON bank_import_rows USING btree (ref_type, ref_id) WHERE ((state = 3) AND blocks_manual);


--
-- Name: bank_import_rows_serial_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX bank_import_rows_serial_uq ON bank_import_rows USING btree (kind, serial) WHERE consumed;


--
-- Name: bank_import_rows_state_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX bank_import_rows_state_idx ON bank_import_rows USING btree (state, created_at) WHERE (state = ANY (ARRAY[1, 2, 3, 6]));


--
-- Name: bank_imports_file_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX bank_imports_file_uq ON bank_imports USING btree (kind, file_sha256) WHERE (status <> 3);


--
-- Name: bank_imports_kind_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX bank_imports_kind_idx ON bank_imports USING btree (kind, created_at DESC);


--
-- Name: buyer_bills_red_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX buyer_bills_red_idx ON buyer_bills USING btree (red_flagged_at) WHERE ((red_flagged_at IS NOT NULL) AND (red_done_at IS NULL));


--
-- Name: buyer_bills_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX buyer_bills_status_idx ON buyer_bills USING btree (invoice_status, requested_at);


--
-- Name: buyer_webhooks_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX buyer_webhooks_user_idx ON buyer_webhooks USING btree (user_id) WHERE (deleted_at IS NULL);


--
-- Name: catalog_gaps_open_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX catalog_gaps_open_idx ON catalog_gaps USING btree (status, last_seen_at DESC);


--
-- Name: cloud_credentials_name_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX cloud_credentials_name_uq ON cloud_credentials USING btree (provider, lower(name)) WHERE (deleted_at IS NULL);


--
-- Name: concentration_clearances_pair_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX concentration_clearances_pair_idx ON concentration_clearances USING btree (seller_id, buyer_id, decided_at DESC);


--
-- Name: concentration_whitelist_pair_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX concentration_whitelist_pair_uq ON concentration_whitelist USING btree (seller_id, buyer_id) WHERE (revoked_at IS NULL);


--
-- Name: contact_requests_open_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX contact_requests_open_idx ON contact_requests USING btree (status, created_at);


--
-- Name: contact_requests_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX contact_requests_user_idx ON contact_requests USING btree (user_id, created_at DESC);


--
-- Name: content_hit_view_requests_hit_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hit_view_requests_hit_idx ON content_hit_view_requests USING btree (hit_id);


--
-- Name: content_hit_view_requests_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX content_hit_view_requests_pending_uq ON content_hit_view_requests USING btree (hit_id, applicant) WHERE (status = 1);


--
-- Name: content_hit_view_requests_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hit_view_requests_status_idx ON content_hit_view_requests USING btree (status, created_at);


--
-- Name: content_hits_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hits_created_idx ON content_hits USING btree (created_at);


--
-- Name: content_hits_purge_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hits_purge_idx ON content_hits USING btree (body_purge_at) WHERE (body_enc IS NOT NULL);


--
-- Name: content_hits_request_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hits_request_idx ON content_hits USING btree (request_id);


--
-- Name: content_hits_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hits_status_idx ON content_hits USING btree (status, created_at DESC);


--
-- Name: content_hits_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_hits_user_idx ON content_hits USING btree (user_id, created_at DESC);


--
-- Name: content_safety_words_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_safety_words_created_idx ON content_safety_words USING btree (created_at DESC);


--
-- Name: content_safety_words_enabled_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX content_safety_words_enabled_idx ON content_safety_words USING btree (category) WHERE enabled;


--
-- Name: content_safety_words_word_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX content_safety_words_word_uq ON content_safety_words USING btree (word);


--
-- Name: coupon_batches_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX coupon_batches_created_idx ON coupon_batches USING btree (created_at DESC);


--
-- Name: coupon_codes_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX coupon_codes_user_idx ON coupon_codes USING btree (redeemed_by, redeemed_at DESC) WHERE (redeemed_by IS NOT NULL);


--
-- Name: coupon_denials_batch_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX coupon_denials_batch_idx ON coupon_denials USING btree (batch_id, created_at DESC);


--
-- Name: disclosure_versions_code_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX disclosure_versions_code_idx ON disclosure_versions USING btree (code, effective_from DESC);


--
-- Name: dispute_events_dispute_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX dispute_events_dispute_idx ON dispute_events USING btree (dispute_id, created_at, id);


--
-- Name: dispute_items_active_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX dispute_items_active_uq ON dispute_items USING btree (usage_record_id) WHERE active;


--
-- Name: dispute_items_dispute_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX dispute_items_dispute_idx ON dispute_items USING btree (dispute_id);


--
-- Name: disputes_buyer_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX disputes_buyer_idx ON disputes USING btree (buyer_id, created_at DESC);


--
-- Name: disputes_resubmit_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX disputes_resubmit_uq ON disputes USING btree (resubmit_of) WHERE (resubmit_of IS NOT NULL);


--
-- Name: disputes_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX disputes_seller_idx ON disputes USING btree (seller_id, status);


--
-- Name: disputes_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX disputes_status_idx ON disputes USING btree (status, created_at);


--
-- Name: egress_denied_logs_asset_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX egress_denied_logs_asset_idx ON egress_denied_logs USING btree (asset_id, created_at DESC) WHERE (asset_id IS NOT NULL);


--
-- Name: egress_denied_logs_asset_slot_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX egress_denied_logs_asset_slot_idx ON egress_denied_logs USING btree (asset_id, route_slot, route_rev, created_at DESC) WHERE (asset_id IS NOT NULL);


--
-- Name: egress_denied_logs_host_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX egress_denied_logs_host_idx ON egress_denied_logs USING btree (host, created_at DESC);


--
-- Name: egress_denied_logs_time_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX egress_denied_logs_time_idx ON egress_denied_logs USING btree (created_at DESC);


--
-- Name: email_deliveries_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX email_deliveries_user_idx ON email_deliveries USING btree (user_id, created_at DESC);


--
-- Name: email_dev_inbox_to_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX email_dev_inbox_to_idx ON email_dev_inbox USING btree (lower(to_addr), created_at DESC);


--
-- Name: engine_sync_tasks_object_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX engine_sync_tasks_object_idx ON engine_sync_tasks USING btree ((((split_part(kind, '.'::text, 1) || '/'::text) || object_id)), object_version);


--
-- Name: engine_sync_tasks_run_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX engine_sync_tasks_run_idx ON engine_sync_tasks USING btree (status, next_run_at);


--
-- Name: engine_user_keys_hash_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX engine_user_keys_hash_uq ON engine_user_keys USING btree (engine_key_hash);


--
-- Name: fee_rebates_period_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX fee_rebates_period_uq ON fee_rebates USING btree (seller_id, period) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: fee_rebates_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX fee_rebates_seller_idx ON fee_rebates USING btree (seller_id, period);


--
-- Name: files_owner_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX files_owner_idx ON files USING btree (owner_type, owner_id, created_at DESC);


--
-- Name: gateway_blocklist_active_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX gateway_blocklist_active_idx ON gateway_blocklist USING btree (scope, scope_id) WHERE (lifted_at IS NULL);


--
-- Name: gateway_rejections_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX gateway_rejections_created_idx ON gateway_rejections USING btree (created_at);


--
-- Name: gateway_rejections_req_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX gateway_rejections_req_idx ON gateway_rejections USING btree (request_id);


--
-- Name: gateway_rejections_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX gateway_rejections_user_idx ON gateway_rejections USING btree (user_id, created_at DESC);


--
-- Name: identity_signals_value_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_signals_value_idx ON identity_signals USING btree (kind, value_hash);


--
-- Name: identity_verification_events_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verification_events_idx ON identity_verification_events USING btree (verification_id, created_at);


--
-- Name: identity_verifications_approved_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX identity_verifications_approved_uq ON identity_verifications USING btree (kind, id_no_hash) WHERE (status = 3);


--
-- Name: identity_verifications_hash_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verifications_hash_idx ON identity_verifications USING btree (id_no_hash);


--
-- Name: identity_verifications_idem_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX identity_verifications_idem_uq ON identity_verifications USING btree (user_id, idem_key) WHERE (idem_key IS NOT NULL);


--
-- Name: identity_verifications_legal_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verifications_legal_idx ON identity_verifications USING btree (legal_person_hash) WHERE (legal_person_hash IS NOT NULL);


--
-- Name: identity_verifications_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX identity_verifications_open_uq ON identity_verifications USING btree (user_id) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: identity_verifications_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verifications_status_idx ON identity_verifications USING btree (status, submitted_at);


--
-- Name: identity_verifications_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verifications_user_idx ON identity_verifications USING btree (user_id, submitted_at DESC);


--
-- Name: identity_verifications_valid_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX identity_verifications_valid_idx ON identity_verifications USING btree (valid_until) WHERE ((status = 3) AND (valid_until IS NOT NULL));


--
-- Name: income_auto_transfer_rules_enabled_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX income_auto_transfer_rules_enabled_idx ON income_auto_transfer_rules USING btree (user_id) WHERE enabled;


--
-- Name: income_transfers_auto_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX income_transfers_auto_idx ON income_transfers USING btree (user_id, created_at) WHERE auto;


--
-- Name: income_transfers_one_review_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX income_transfers_one_review_uq ON income_transfers USING btree (user_id) WHERE (status = 2);


--
-- Name: income_transfers_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX income_transfers_status_idx ON income_transfers USING btree (status, created_at);


--
-- Name: income_transfers_unabsorbed_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX income_transfers_unabsorbed_idx ON income_transfers USING btree (user_id) WHERE ((mode = 1) AND (absorbed_statement_id IS NULL) AND (status = ANY (ARRAY[1, 2])));


--
-- Name: income_transfers_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX income_transfers_user_idx ON income_transfers USING btree (user_id, created_at DESC);


--
-- Name: init_import_requests_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX init_import_requests_pending_uq ON init_import_requests USING btree ((true)) WHERE (status = 1);


--
-- Name: init_import_requests_requested_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX init_import_requests_requested_idx ON init_import_requests USING btree (requested_at DESC);


--
-- Name: invoice_checks_statement_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX invoice_checks_statement_idx ON invoice_checks USING btree (statement_id, created_at DESC);


--
-- Name: invoice_checks_target_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX invoice_checks_target_idx ON invoice_checks USING btree (target, target_id, created_at DESC);


--
-- Name: kyc_audits_open_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX kyc_audits_open_idx ON kyc_audits USING btree (due_at) WHERE (result IS NULL);


--
-- Name: listing_audits_open_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_audits_open_idx ON listing_audits USING btree (seller_id, due_at) WHERE (result IS NULL);


--
-- Name: listing_auto_retests_next_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_auto_retests_next_idx ON listing_auto_retests USING btree (next_at);


--
-- Name: listing_metrics_history_day_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_metrics_history_day_idx ON listing_metrics_history USING btree (day);


--
-- Name: listing_price_rules_due_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_price_rules_due_idx ON listing_price_rules USING btree (last_run_day) WHERE enabled;


--
-- Name: listing_price_rules_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_price_rules_seller_idx ON listing_price_rules USING btree (seller_id);


--
-- Name: listing_prices_change_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_prices_change_idx ON listing_prices USING btree (listing_id, created_at) WHERE (change_kind > 0);


--
-- Name: listing_prices_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_prices_listing_idx ON listing_prices USING btree (listing_id, effective_from DESC);


--
-- Name: listing_reviews_active_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX listing_reviews_active_uq ON listing_reviews USING btree (listing_id) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: listing_reviews_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_reviews_listing_idx ON listing_reviews USING btree (listing_id);


--
-- Name: listing_reviews_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_reviews_status_idx ON listing_reviews USING btree (status, submitted_at);


--
-- Name: listing_reviews_version_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_reviews_version_idx ON listing_reviews USING btree (asset_version_id);


--
-- Name: listing_route_daily_day; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_route_daily_day ON listing_route_daily USING btree (day);


--
-- Name: listing_stats_5m_bucket_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listing_stats_5m_bucket_idx ON ONLY listing_stats_5m USING btree (bucket_start);


--
-- Name: listings_asset_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listings_asset_idx ON listings USING btree (asset_id);


--
-- Name: listings_asset_model_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX listings_asset_model_open_uq ON listings USING btree (asset_id, model_code) WHERE (po_item_id IS NULL);


--
-- Name: listings_model_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listings_model_status_idx ON listings USING btree (model_code, status);


--
-- Name: listings_overhead_due_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listings_overhead_due_idx ON listings USING btree (overhead_bearer_effective_at) WHERE (overhead_bearer_effective_at IS NOT NULL);


--
-- Name: listings_po_item_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX listings_po_item_uq ON listings USING btree (po_item_id) WHERE (po_item_id IS NOT NULL);


--
-- Name: listings_seller_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listings_seller_status_idx ON listings USING btree (seller_id, status);


--
-- Name: listings_status_changed_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX listings_status_changed_idx ON listings USING btree (status, status_changed_at);


--
-- Name: market_price_hourly_hour_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX market_price_hourly_hour_idx ON market_price_hourly USING btree (hour);


--
-- Name: messages_dedupe_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX messages_dedupe_uq ON messages USING btree (user_id, dedupe_key) WHERE (dedupe_key IS NOT NULL);


--
-- Name: messages_unread_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX messages_unread_idx ON messages USING btree (user_id) WHERE (read_at IS NULL);


--
-- Name: messages_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX messages_user_idx ON messages USING btree (user_id, created_at DESC);


--
-- Name: models_catalog_aliases_gin; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX models_catalog_aliases_gin ON models_catalog USING gin (aliases);


--
-- Name: official_endpoints_enabled_host_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX official_endpoints_enabled_host_idx ON official_endpoints USING btree (host) WHERE (status = 2);


--
-- Name: official_endpoints_pending_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX official_endpoints_pending_idx ON official_endpoints USING btree (requested_at) WHERE (pending_action IS NOT NULL);


--
-- Name: payout_accounts_default_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX payout_accounts_default_uq ON payout_accounts USING btree (user_id) WHERE (is_default AND (status <> 4));


--
-- Name: payout_accounts_hash_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX payout_accounts_hash_idx ON payout_accounts USING btree (account_no_hash);


--
-- Name: payout_accounts_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX payout_accounts_user_idx ON payout_accounts USING btree (user_id);


--
-- Name: platform_ledgers_account_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX platform_ledgers_account_idx ON platform_ledgers USING btree (account_code, id);


--
-- Name: po_availability_checks_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_availability_checks_po_idx ON po_availability_checks USING btree (po_id, period_from DESC);


--
-- Name: po_deductions_open_recovery_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_deductions_open_recovery_idx ON po_deductions USING btree (supplier_id) WHERE ((status = 5) AND (recovered < to_receivable));


--
-- Name: po_deductions_overdue_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_deductions_overdue_idx ON po_deductions USING btree (supplier_id) WHERE ((status = 5) AND (recovered < to_receivable) AND (overdue_at IS NOT NULL));


--
-- Name: po_deductions_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_deductions_po_idx ON po_deductions USING btree (po_id, created_at DESC);


--
-- Name: po_deductions_refund_payment_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_deductions_refund_payment_uq ON po_deductions USING btree (refund_payment_id) WHERE (refund_payment_id IS NOT NULL);


--
-- Name: po_deductions_statement_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_deductions_statement_uq ON po_deductions USING btree (statement_id) WHERE (statement_id IS NOT NULL);


--
-- Name: po_deductions_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_deductions_status_idx ON po_deductions USING btree (status, updated_at DESC);


--
-- Name: po_events_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_events_po_idx ON po_events USING btree (po_id, created_at, id);


--
-- Name: po_grade_reviews_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_grade_reviews_po_idx ON po_grade_reviews USING btree (po_id, created_at DESC);


--
-- Name: po_hold_consumed_ledger_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_hold_consumed_ledger_idx ON po_hold_consumed USING btree (recovery_ledger_id);


--
-- Name: po_hold_consumed_review_open_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_hold_consumed_review_open_idx ON po_hold_consumed_review USING btree (supplier_id) WHERE (resolved_at IS NULL);


--
-- Name: po_ledger_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_ledger_po_idx ON po_ledger USING btree (po_id, created_at DESC, id DESC);


--
-- Name: po_payments_refund_deadline_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_payments_refund_deadline_idx ON po_payments USING btree (deadline_at) WHERE ((kind = 2) AND (status = ANY (ARRAY[2, 5])));


--
-- Name: po_payments_statement_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_payments_statement_idx ON po_payments USING btree (statement_id) WHERE (statement_id IS NOT NULL);


--
-- Name: po_payments_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_payments_status_idx ON po_payments USING btree (status, created_at DESC);


--
-- Name: po_recovery_ledger_ded_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_recovery_ledger_ded_idx ON po_recovery_ledger USING btree (deduction_id, created_at);


--
-- Name: po_recovery_ledger_supplier_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_recovery_ledger_supplier_idx ON po_recovery_ledger USING btree (supplier_id, created_at DESC);


--
-- Name: po_sale_price_requests_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_sale_price_requests_pending_uq ON po_sale_price_requests USING btree (po_item_id) WHERE (status = 1);


--
-- Name: po_statements_period_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_statements_period_uq ON po_statements USING btree (po_id, period_start) WHERE ((status <> 6) AND (NOT is_final));


--
-- Name: po_statements_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_statements_status_idx ON po_statements USING btree (status, confirm_deadline);


--
-- Name: po_statements_supplier_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_statements_supplier_idx ON po_statements USING btree (supplier_id, period_start DESC);


--
-- Name: po_stmt_claims_stmt_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_stmt_claims_stmt_idx ON po_stmt_claims USING btree (statement_id);


--
-- Name: po_supplier_invoices_no_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_supplier_invoices_no_uq ON po_supplier_invoices USING btree (invoice_code, invoice_number) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: po_supplier_invoices_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX po_supplier_invoices_pending_uq ON po_supplier_invoices USING btree (statement_id) WHERE (status = 1);


--
-- Name: po_supplier_invoices_stmt_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_supplier_invoices_stmt_idx ON po_supplier_invoices USING btree (statement_id, created_at DESC);


--
-- Name: po_supplier_invoices_todo_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX po_supplier_invoices_todo_idx ON po_supplier_invoices USING btree (created_at) WHERE (status = 1);


--
-- Name: projects_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX projects_user_idx ON projects USING btree (user_id, created_at DESC);


--
-- Name: projects_user_name_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX projects_user_name_uq ON projects USING btree (user_id, name) WHERE (archived_at IS NULL);


--
-- Name: purchase_order_items_live_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX purchase_order_items_live_uq ON purchase_order_items USING btree (asset_id, model_code) WHERE live;


--
-- Name: purchase_order_items_po_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX purchase_order_items_po_idx ON purchase_order_items USING btree (po_id);


--
-- Name: purchase_order_items_reserve_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX purchase_order_items_reserve_idx ON purchase_order_items USING btree (asset_id, model_code) WHERE reserve_active;


--
-- Name: purchase_orders_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX purchase_orders_status_idx ON purchase_orders USING btree (status, updated_at DESC);


--
-- Name: purchase_orders_supplier_app_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX purchase_orders_supplier_app_idx ON purchase_orders USING btree (supplier_app_id) WHERE (supplier_app_id IS NOT NULL);


--
-- Name: purchase_orders_supplier_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX purchase_orders_supplier_idx ON purchase_orders USING btree (supplier_id, created_at DESC);


--
-- Name: recharge_order_handoffs_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_order_handoffs_open_uq ON recharge_order_handoffs USING btree (order_id) WHERE (closed_at IS NULL);


--
-- Name: recharge_order_handoffs_order_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_order_handoffs_order_idx ON recharge_order_handoffs USING btree (order_id, created_at DESC);


--
-- Name: recharge_orders_abnormal_auto_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_orders_abnormal_auto_idx ON recharge_orders USING btree (abnormal_auto_tried_at NULLS FIRST, created_at) WHERE ((status = 4) AND (abnormal_auto_at IS NULL));


--
-- Name: recharge_orders_pending_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_orders_pending_idx ON recharge_orders USING btree (created_at) WHERE (status = 1);


--
-- Name: recharge_orders_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_orders_status_idx ON recharge_orders USING btree (status, created_at);


--
-- Name: recharge_orders_trade_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_orders_trade_uq ON recharge_orders USING btree (channel, channel_trade_no) WHERE (channel_trade_no IS NOT NULL);


--
-- Name: recharge_orders_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_orders_user_idx ON recharge_orders USING btree (user_id, created_at DESC);


--
-- Name: recharge_refunds_active_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_refunds_active_uq ON recharge_refunds USING btree (order_id) WHERE (status = ANY (ARRAY[1, 2, 3]));


--
-- Name: recharge_refunds_auto_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_auto_idx ON recharge_refunds USING btree (settled_at) WHERE ((status = 2) AND (auto_checked_at IS NULL));


--
-- Name: recharge_refunds_batch_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_batch_idx ON recharge_refunds USING btree (batch_no) WHERE (batch_no IS NOT NULL);


--
-- Name: recharge_refunds_channel_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_refunds_channel_uq ON recharge_refunds USING btree (channel_refund_no) WHERE (channel_refund_no IS NOT NULL);


--
-- Name: recharge_refunds_hold_ref_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_refunds_hold_ref_uq ON recharge_refunds USING btree (hold_ref_id) WHERE (hold_ref_id IS NOT NULL);


--
-- Name: recharge_refunds_order_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_order_idx ON recharge_refunds USING btree (order_id);


--
-- Name: recharge_refunds_retry_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_retry_idx ON recharge_refunds USING btree (next_retry_at) WHERE (next_retry_at IS NOT NULL);


--
-- Name: recharge_refunds_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_status_idx ON recharge_refunds USING btree (status, created_at);


--
-- Name: recharge_refunds_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_refunds_user_idx ON recharge_refunds USING btree (user_id, created_at DESC);


--
-- Name: recharge_returns_dup_trade_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_returns_dup_trade_uq ON recharge_returns USING btree (channel, channel_trade_no) WHERE (kind = 2);


--
-- Name: recharge_returns_order_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_returns_order_idx ON recharge_returns USING btree (order_id, created_at DESC);


--
-- Name: recharge_returns_order_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX recharge_returns_order_open_uq ON recharge_returns USING btree (order_id) WHERE (kind = 1);


--
-- Name: recharge_returns_processing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_returns_processing_idx ON recharge_returns USING btree (updated_at) WHERE (status = 2);


--
-- Name: recharge_returns_retry_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_returns_retry_idx ON recharge_returns USING btree (next_retry_at) WHERE ((status = 4) AND (next_retry_at IS NOT NULL));


--
-- Name: recharge_returns_todo_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX recharge_returns_todo_idx ON recharge_returns USING btree (created_at) WHERE (status = ANY (ARRAY[1, 4]));


--
-- Name: reconcile_diffs_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX reconcile_diffs_status_idx ON reconcile_diffs USING btree (status, created_at DESC);


--
-- Name: reconcile_listing_gaps_day_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX reconcile_listing_gaps_day_idx ON reconcile_listing_gaps USING btree (day) WHERE (missing_n > 0);


--
-- Name: reconcile_runs_window_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX reconcile_runs_window_idx ON reconcile_runs USING btree (kind, window_end DESC);


--
-- Name: referral_rewards_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX referral_rewards_created_idx ON referral_rewards USING btree (created_at DESC);


--
-- Name: referral_rewards_inviter_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX referral_rewards_inviter_idx ON referral_rewards USING btree (inviter_id, created_at DESC);


--
-- Name: related_party_links_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX related_party_links_status_idx ON related_party_links USING btree (status, detected_at);


--
-- Name: request_meters_base_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX request_meters_base_idx ON ONLY request_meters USING btree (base_request_id);


--
-- Name: request_meters_unbilled_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX request_meters_unbilled_idx ON ONLY request_meters USING btree (created_at, request_id) WHERE (billed_at IS NULL);


--
-- Name: request_meters_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX request_meters_user_idx ON ONLY request_meters USING btree (user_id, created_at);


--
-- Name: risk_events_dedupe_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX risk_events_dedupe_uq ON risk_events USING btree (rule_code, dedupe_key) WHERE (dedupe_key IS NOT NULL);


--
-- Name: risk_events_rule_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX risk_events_rule_idx ON risk_events USING btree (rule_code, created_at DESC);


--
-- Name: risk_events_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX risk_events_status_idx ON risk_events USING btree (status, created_at);


--
-- Name: risk_events_subject_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX risk_events_subject_idx ON risk_events USING btree (subject_type, subject_id, created_at DESC);


--
-- Name: seller_case_holds_active_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_case_holds_active_idx ON seller_case_holds USING btree (case_id) WHERE (released_at IS NULL);


--
-- Name: seller_case_reviews_case_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_case_reviews_case_idx ON seller_case_reviews USING btree (case_id, created_at);


--
-- Name: seller_cases_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX seller_cases_open_uq ON seller_cases USING btree (listing_id) WHERE (status = ANY (ARRAY[1, 2, 3, 4]));


--
-- Name: seller_cases_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_cases_seller_idx ON seller_cases USING btree (seller_id, status, opened_at DESC);


--
-- Name: seller_cases_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_cases_status_idx ON seller_cases USING btree (status, opened_at DESC);


--
-- Name: seller_grade_overrides_expiry_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_grade_overrides_expiry_idx ON seller_grade_overrides USING btree (expires_at) WHERE (status = 2);


--
-- Name: seller_grade_overrides_live_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX seller_grade_overrides_live_uq ON seller_grade_overrides USING btree (seller_id) WHERE (status = ANY (ARRAY[1, 2]));


--
-- Name: seller_grade_overrides_pending_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_grade_overrides_pending_idx ON seller_grade_overrides USING btree (created_at) WHERE (status = 1);


--
-- Name: seller_grade_overrides_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_grade_overrides_seller_idx ON seller_grade_overrides USING btree (seller_id, created_at DESC);


--
-- Name: seller_grades_grade_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_grades_grade_idx ON seller_grades USING btree (grade);


--
-- Name: seller_invoice_checks_invoice_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_invoice_checks_invoice_idx ON seller_invoice_checks USING btree (invoice_id, created_at DESC);


--
-- Name: seller_invoices_no_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_invoices_no_idx ON seller_invoices USING btree (upper(invoice_no)) WHERE (invoice_no IS NOT NULL);


--
-- Name: seller_invoices_request_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_invoices_request_idx ON seller_invoices USING btree (settlement_request_id);


--
-- Name: seller_ledgers_ref_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX seller_ledgers_ref_uq ON seller_ledgers USING btree (ref_type, ref_id, seller_id, account, type);


--
-- Name: seller_ledgers_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_ledgers_seller_idx ON seller_ledgers USING btree (seller_id, account, created_at DESC);


--
-- Name: seller_profile_change_requests_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX seller_profile_change_requests_pending_uq ON seller_profile_change_requests USING btree (user_id) WHERE (status = 1);


--
-- Name: seller_profile_change_requests_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX seller_profile_change_requests_status_idx ON seller_profile_change_requests USING btree (status, requested_at DESC);


--
-- Name: sensitive_pi_consents_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX sensitive_pi_consents_user_idx ON sensitive_pi_consents USING btree (user_id, scene, consented_at DESC);


--
-- Name: service_fee_rules_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX service_fee_rules_pending_uq ON service_fee_rules USING btree (scope, scope_id) WHERE (status = 1);


--
-- Name: service_fee_rules_scope_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX service_fee_rules_scope_idx ON service_fee_rules USING btree (scope, scope_id, effective_from DESC);


--
-- Name: setting_change_requests_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX setting_change_requests_pending_uq ON setting_change_requests USING btree (key) WHERE (status = 1);


--
-- Name: setting_change_requests_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX setting_change_requests_status_idx ON setting_change_requests USING btree (status, requested_at DESC);


--
-- Name: settlement_entries_hold_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_hold_idx ON settlement_entries USING btree (seller_id) WHERE (hold_flags <> 0);


--
-- Name: settlement_entries_overdraft_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_overdraft_idx ON settlement_entries USING btree (buyer_id, id) WHERE ((((hold_flags)::integer & 8) <> 0) AND (type = 1));


--
-- Name: settlement_entries_pair_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_pair_idx ON settlement_entries USING btree (seller_id, buyer_id, created_at);


--
-- Name: settlement_entries_releasable_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_releasable_idx ON settlement_entries USING btree (release_at) WHERE ((released_at IS NULL) AND (posted_batch_id IS NOT NULL));


--
-- Name: settlement_entries_release_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_release_idx ON settlement_entries USING btree (seller_id, status, release_at);


--
-- Name: settlement_entries_reversal_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX settlement_entries_reversal_uq ON settlement_entries USING btree (reverses_entry_id, reversal_seq) WHERE (type = 3);


--
-- Name: settlement_entries_reverses_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_reverses_idx ON settlement_entries USING btree (reverses_entry_id) WHERE (reverses_entry_id IS NOT NULL);


--
-- Name: settlement_entries_statement_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_statement_idx ON settlement_entries USING btree (statement_id) WHERE (statement_id IS NOT NULL);


--
-- Name: settlement_entries_unposted_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_unposted_idx ON settlement_entries USING btree (posted_batch_id) WHERE (posted_batch_id IS NULL);


--
-- Name: settlement_entries_unstated_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entries_unstated_idx ON settlement_entries USING btree (seller_id, settle_at) WHERE ((statement_id IS NULL) AND (released_at IS NOT NULL));


--
-- Name: settlement_entries_usage_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX settlement_entries_usage_uq ON settlement_entries USING btree (usage_record_id) WHERE (type = ANY (ARRAY[1, 2]));


--
-- Name: settlement_entry_actions_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX settlement_entry_actions_pending_uq ON settlement_entry_actions USING btree (entry_id) WHERE (status = 1);


--
-- Name: settlement_entry_actions_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_entry_actions_status_idx ON settlement_entry_actions USING btree (status, created_at);


--
-- Name: settlement_requests_auto_review_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_requests_auto_review_idx ON settlement_requests USING btree (updated_at) WHERE ((status = 2) AND (reviewer_id IS NULL) AND (auto_review_at IS NULL));


--
-- Name: settlement_requests_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_requests_seller_idx ON settlement_requests USING btree (seller_id, created_at DESC);


--
-- Name: settlement_requests_statements_gin; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_requests_statements_gin ON settlement_requests USING gin (statement_ids);


--
-- Name: settlement_requests_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX settlement_requests_status_idx ON settlement_requests USING btree (status, created_at);


--
-- Name: staff_notifications_list; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX staff_notifications_list ON staff_notifications USING btree (staff_id, created_at DESC);


--
-- Name: staff_notifications_unread; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX staff_notifications_unread ON staff_notifications USING btree (staff_id, created_at DESC) WHERE (read_at IS NULL);


--
-- Name: statement_concentration_reviews_pending_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX statement_concentration_reviews_pending_uq ON statement_concentration_reviews USING btree (statement_id) WHERE (status = 1);


--
-- Name: statement_late_disputes_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX statement_late_disputes_open_uq ON statement_late_disputes USING btree (statement_id) WHERE (status = 1);


--
-- Name: statement_late_disputes_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX statement_late_disputes_status_idx ON statement_late_disputes USING btree (status, created_at);


--
-- Name: statements_after_lock_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX statements_after_lock_idx ON statements USING btree (after_lock_tried_at NULLS FIRST, locked_at) WHERE ((status = 4) AND (after_lock = ANY (ARRAY[1, 2])) AND (after_lock_done_at IS NULL));


--
-- Name: statements_pending_confirm_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX statements_pending_confirm_idx ON statements USING btree (created_at) WHERE (status = 1);


--
-- Name: statements_period_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX statements_period_uq ON statements USING btree (seller_id, period_start, period_end) WHERE (status <> 6);


--
-- Name: statements_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX statements_seller_idx ON statements USING btree (seller_id, period_start DESC);


--
-- Name: statements_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX statements_status_idx ON statements USING btree (status, created_at);


--
-- Name: status_incident_updates_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX status_incident_updates_idx ON status_incident_updates USING btree (incident_id, created_at, id);


--
-- Name: status_incidents_active_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX status_incidents_active_idx ON status_incidents USING btree (started_at DESC) WHERE ((resolved_at IS NULL) AND (NOT hidden));


--
-- Name: status_incidents_recent_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX status_incidents_recent_idx ON status_incidents USING btree (COALESCE(resolved_at, started_at) DESC);


--
-- Name: supplier_app_events_app_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX supplier_app_events_app_idx ON supplier_app_events USING btree (app_id, created_at);


--
-- Name: supplier_applications_live_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX supplier_applications_live_uq ON supplier_applications USING btree (user_id) WHERE (status = ANY (ARRAY[1, 2, 3, 4]));


--
-- Name: supplier_applications_todo_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX supplier_applications_todo_idx ON supplier_applications USING btree (status, submitted_at) WHERE (status = ANY (ARRAY[2, 3]));


--
-- Name: supplier_applications_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX supplier_applications_user_idx ON supplier_applications USING btree (user_id, created_at DESC);


--
-- Name: supplier_platforms_seller_host_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX supplier_platforms_seller_host_uq ON supplier_platforms USING btree (seller_id, base_host, base_port) WHERE (deleted_at IS NULL);


--
-- Name: supplier_platforms_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX supplier_platforms_seller_idx ON supplier_platforms USING btree (seller_id) WHERE (deleted_at IS NULL);


--
-- Name: trial_credit_grants_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trial_credit_grants_created_idx ON trial_credit_grants USING btree (created_at);


--
-- Name: trial_credit_grants_device_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trial_credit_grants_device_idx ON trial_credit_grants USING btree (device_hash) WHERE (amount > 0);


--
-- Name: trial_credit_grants_ip_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trial_credit_grants_ip_idx ON trial_credit_grants USING btree (ip_hash, created_at) WHERE (amount > 0);


--
-- Name: trust_appeal_events_appeal_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trust_appeal_events_appeal_idx ON trust_appeal_events USING btree (appeal_id, created_at);


--
-- Name: trust_appeals_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trust_appeals_listing_idx ON trust_appeals USING btree (listing_id, decided_at DESC) WHERE (listing_id IS NOT NULL);


--
-- Name: trust_appeals_open_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX trust_appeals_open_uq ON trust_appeals USING btree (seller_id, COALESCE(listing_id, (0)::bigint), target) WHERE (status = ANY (ARRAY[1, 5, 6]));


--
-- Name: trust_appeals_period_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trust_appeals_period_idx ON trust_appeals USING btree (seller_id, exclude_to) WHERE ((status = 2) AND (exclude_from IS NOT NULL));


--
-- Name: trust_appeals_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trust_appeals_seller_idx ON trust_appeals USING btree (seller_id, created_at DESC);


--
-- Name: trust_appeals_status_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX trust_appeals_status_idx ON trust_appeals USING btree (status, created_at);


--
-- Name: upstream_cost_changes_asset_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX upstream_cost_changes_asset_idx ON upstream_cost_changes USING btree (asset_id, confirmed_at DESC);


--
-- Name: upstream_cost_changes_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX upstream_cost_changes_seller_idx ON upstream_cost_changes USING btree (seller_id, confirmed_at DESC);


--
-- Name: usage_daily_day_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_daily_day_idx ON usage_daily USING btree (day);


--
-- Name: usage_daily_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_daily_seller_idx ON usage_daily USING btree (seller_id, day DESC);


--
-- Name: usage_daily_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_daily_user_idx ON usage_daily USING btree (user_id, day DESC);


--
-- Name: usage_events_raw_call_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_events_raw_call_idx ON usage_events_raw USING btree (litellm_call_id);


--
-- Name: usage_events_raw_check_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_events_raw_check_idx ON usage_events_raw USING btree (next_check_at) WHERE (processed_at IS NULL);


--
-- Name: usage_events_raw_pending_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_events_raw_pending_idx ON usage_events_raw USING btree (processed_at) WHERE (processed_at IS NULL);


--
-- Name: usage_events_raw_received_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_events_raw_received_idx ON usage_events_raw USING btree (received_at);


--
-- Name: usage_hourly_bucket_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_hourly_bucket_idx ON usage_hourly USING btree (bucket_start);


--
-- Name: usage_hourly_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_hourly_seller_idx ON usage_hourly USING btree (seller_id, bucket_start DESC);


--
-- Name: usage_hourly_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_hourly_user_idx ON usage_hourly USING btree (user_id, bucket_start DESC);


--
-- Name: usage_ingest_keys_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_ingest_keys_created_idx ON usage_ingest_keys USING btree (created_at);


--
-- Name: usage_pending_deadline_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_pending_deadline_idx ON usage_pending USING btree (deadline);


--
-- Name: usage_records_base_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_base_idx ON ONLY usage_records USING btree (base_request_id);


--
-- Name: usage_records_call_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_call_idx ON ONLY usage_records USING btree (litellm_call_id);


--
-- Name: usage_records_client_req_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_client_req_idx ON ONLY usage_records USING btree (user_id, client_request_id) WHERE (client_request_id IS NOT NULL);


--
-- Name: usage_records_group_attr_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_group_attr_idx ON ONLY usage_records USING btree (request_time) WHERE (listing_attribution IS NOT NULL);


--
-- Name: usage_records_key_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_key_idx ON ONLY usage_records USING btree (api_key_id, request_time DESC);


--
-- Name: usage_records_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_listing_idx ON ONLY usage_records USING btree (listing_id, request_time DESC);


--
-- Name: usage_records_po_item_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_po_item_idx ON ONLY usage_records USING btree (po_item_id) WHERE (po_item_id IS NOT NULL);


--
-- Name: usage_records_project_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_project_idx ON ONLY usage_records USING btree (project_id, request_time) WHERE (project_id IS NOT NULL);


--
-- Name: usage_records_seller_ended_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_seller_ended_idx ON ONLY usage_records USING btree (seller_id, ended_at);


--
-- Name: usage_records_seller_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_seller_idx ON ONLY usage_records USING btree (seller_id, request_time DESC);


--
-- Name: usage_records_tag_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_tag_idx ON ONLY usage_records USING btree (user_id, usage_tag, request_time DESC) WHERE (usage_tag IS NOT NULL);


--
-- Name: usage_records_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX usage_records_user_idx ON ONLY usage_records USING btree (user_id, request_time DESC);


--
-- Name: users_created_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX users_created_idx ON users USING btree (created_at DESC);


--
-- Name: users_email_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX users_email_uq ON users USING btree (lower(email)) WHERE (email IS NOT NULL);


--
-- Name: users_invited_by_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX users_invited_by_idx ON users USING btree (invited_by) WHERE (invited_by IS NOT NULL);


--
-- Name: users_managed_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX users_managed_idx ON users USING btree (id) WHERE managed_by_platform;


--
-- Name: verification_probe_calls_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_probe_calls_listing_idx ON verification_probe_calls USING btree (listing_id, created_at DESC);


--
-- Name: verification_probe_calls_overhead_obs_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_probe_calls_overhead_obs_idx ON verification_probe_calls USING btree (listing_id, created_at DESC) WHERE (overhead_observed IS NOT NULL);


--
-- Name: verification_probe_calls_report_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_probe_calls_report_idx ON verification_probe_calls USING btree (report_id) WHERE (report_id IS NOT NULL);


--
-- Name: verification_probe_calls_settle_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_probe_calls_settle_idx ON verification_probe_calls USING btree (created_at, id) WHERE settle;


--
-- Name: verification_questions_set_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_questions_set_idx ON verification_questions USING btree (set_version, kind);


--
-- Name: verification_reports_active_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX verification_reports_active_uq ON verification_reports USING btree (listing_id) WHERE (state = ANY (ARRAY[1, 2]));


--
-- Name: verification_reports_baseline_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_reports_baseline_idx ON verification_reports USING btree (finished_at) WHERE ((state = 3) AND (trigger = ANY (ARRAY[1, 5])));


--
-- Name: verification_reports_gray_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_reports_gray_idx ON verification_reports USING btree (finished_at DESC) WHERE ((verdict = 3) AND (decision IS NULL));


--
-- Name: verification_reports_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_reports_listing_idx ON verification_reports USING btree (listing_id, started_at DESC);


--
-- Name: verification_reports_queue_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_reports_queue_idx ON verification_reports USING btree (not_before) WHERE (state = ANY (ARRAY[1, 2]));


--
-- Name: verification_reports_request_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_reports_request_idx ON verification_reports USING btree (listing_id, requested_by_type, created_at DESC);


--
-- Name: verification_self_tests_listing_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_self_tests_listing_idx ON verification_self_tests USING btree (listing_id, created_at DESC);


--
-- Name: verification_self_tests_queue_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX verification_self_tests_queue_idx ON verification_self_tests USING btree (created_at) WHERE (state = ANY (ARRAY[1, 2]));


--
-- Name: wallet_transactions_ref_uq; Type: INDEX; Schema: -; Owner: -
--

CREATE UNIQUE INDEX wallet_transactions_ref_uq ON wallet_transactions USING btree (ref_type, ref_id, user_id, ledger, type);


--
-- Name: wallet_transactions_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX wallet_transactions_user_idx ON wallet_transactions USING btree (user_id, created_at DESC);


--
-- Name: webhook_deliveries_hook_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX webhook_deliveries_hook_idx ON webhook_deliveries USING btree (webhook_id, created_at DESC);


--
-- Name: webhook_deliveries_user_idx; Type: INDEX; Schema: -; Owner: -
--

CREATE INDEX webhook_deliveries_user_idx ON webhook_deliveries USING btree (user_id, created_at DESC);


--
-- Name: adjustments adjustments_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER adjustments_touch BEFORE UPDATE ON adjustments FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: agreement_render_params agreement_render_params_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER agreement_render_params_append_only BEFORE DELETE OR UPDATE ON agreement_render_params FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: agreement_signatures agreement_signatures_hash; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER agreement_signatures_hash BEFORE INSERT ON agreement_signatures FOR EACH ROW EXECUTE FUNCTION st_agreement_signature_hash();


--
-- Name: agreements agreements_render_params; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER agreements_render_params BEFORE INSERT ON agreements FOR EACH ROW EXECUTE FUNCTION st_agreement_render_params_fill();


--
-- Name: agreements agreements_render_params_frozen; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER agreements_render_params_frozen BEFORE UPDATE ON agreements FOR EACH ROW EXECUTE FUNCTION st_agreement_render_params_frozen();


--
-- Name: announcements announcements_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER announcements_touch BEFORE UPDATE ON announcements FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: api_keys api_keys_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER api_keys_touch BEFORE UPDATE ON api_keys FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: asset_probe_tasks asset_probe_tasks_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER asset_probe_tasks_touch BEFORE UPDATE ON asset_probe_tasks FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: assets assets_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER assets_touch BEFORE UPDATE ON assets FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: audit_chain_roots audit_chain_roots_guard; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER audit_chain_roots_guard BEFORE DELETE OR UPDATE ON audit_chain_roots FOR EACH ROW EXECUTE FUNCTION st_audit_roots_guard();


--
-- Name: audit_logs audit_logs_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER audit_logs_append_only BEFORE DELETE OR UPDATE ON audit_logs FOR EACH ROW EXECUTE FUNCTION st_audit_logs_guard();


--
-- Name: disputes disputes_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER disputes_touch BEFORE UPDATE ON disputes FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: engine_sync_tasks engine_sync_tasks_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER engine_sync_tasks_touch BEFORE UPDATE ON engine_sync_tasks FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: fee_rebates fee_rebates_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER fee_rebates_touch BEFORE UPDATE ON fee_rebates FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: identity_verifications identity_verifications_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER identity_verifications_touch BEFORE UPDATE ON identity_verifications FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: income_transfers income_transfers_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER income_transfers_touch BEFORE UPDATE ON income_transfers FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: invoice_profiles invoice_profiles_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER invoice_profiles_touch BEFORE UPDATE ON invoice_profiles FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: listing_reviews listing_reviews_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER listing_reviews_touch BEFORE UPDATE ON listing_reviews FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: listings listings_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER listings_touch BEFORE UPDATE ON listings FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: models_catalog models_catalog_aliases_chk; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER models_catalog_aliases_chk BEFORE INSERT OR UPDATE OF aliases, model_code ON models_catalog FOR EACH ROW EXECUTE FUNCTION st_check_model_aliases();


--
-- Name: models_catalog models_catalog_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER models_catalog_touch BEFORE UPDATE ON models_catalog FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: notify_settings notify_settings_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER notify_settings_touch BEFORE UPDATE ON notify_settings FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: official_endpoints official_endpoints_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER official_endpoints_touch BEFORE UPDATE ON official_endpoints FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: payout_accounts payout_accounts_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER payout_accounts_touch BEFORE UPDATE ON payout_accounts FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: platform_accounts platform_accounts_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER platform_accounts_touch BEFORE UPDATE ON platform_accounts FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: platform_ledgers platform_ledgers_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER platform_ledgers_append_only BEFORE DELETE OR UPDATE ON platform_ledgers FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: po_deductions po_deductions_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER po_deductions_touch BEFORE UPDATE ON po_deductions FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: po_ledger po_ledger_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER po_ledger_append_only BEFORE DELETE OR UPDATE ON po_ledger FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: po_payments po_payments_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER po_payments_touch BEFORE UPDATE ON po_payments FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: po_recovery_ledger po_recovery_ledger_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER po_recovery_ledger_append_only BEFORE DELETE OR UPDATE ON po_recovery_ledger FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: po_statements po_statements_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER po_statements_touch BEFORE UPDATE ON po_statements FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: purchase_orders purchase_orders_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER purchase_orders_touch BEFORE UPDATE ON purchase_orders FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: recharge_orders recharge_orders_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER recharge_orders_touch BEFORE UPDATE ON recharge_orders FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: recharge_refunds recharge_refunds_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER recharge_refunds_touch BEFORE UPDATE ON recharge_refunds FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: reconcile_diffs reconcile_diffs_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER reconcile_diffs_touch BEFORE UPDATE ON reconcile_diffs FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: related_party_links related_party_links_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER related_party_links_touch BEFORE UPDATE ON related_party_links FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: risk_events risk_events_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER risk_events_touch BEFORE UPDATE ON risk_events FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: routing_prefs routing_prefs_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER routing_prefs_touch BEFORE UPDATE ON routing_prefs FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: seller_balances seller_balances_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER seller_balances_touch BEFORE UPDATE ON seller_balances FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: seller_ledgers seller_ledgers_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER seller_ledgers_append_only BEFORE DELETE OR UPDATE ON seller_ledgers FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: seller_profiles seller_profiles_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER seller_profiles_touch BEFORE UPDATE ON seller_profiles FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: service_fee_rules service_fee_rules_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER service_fee_rules_touch BEFORE UPDATE ON service_fee_rules FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: settlement_entries settlement_entries_reversal_chk; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER settlement_entries_reversal_chk BEFORE INSERT ON settlement_entries FOR EACH ROW EXECUTE FUNCTION st_check_reversal();


--
-- Name: settlement_entries settlement_entries_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER settlement_entries_touch BEFORE UPDATE ON settlement_entries FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: settlement_requests settlement_requests_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER settlement_requests_touch BEFORE UPDATE ON settlement_requests FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: staff staff_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER staff_touch BEFORE UPDATE ON staff FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: statements statements_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER statements_touch BEFORE UPDATE ON statements FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: system_settings system_settings_default; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER system_settings_default BEFORE INSERT ON system_settings FOR EACH ROW EXECUTE FUNCTION st_system_settings_default();


--
-- Name: system_settings system_settings_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER system_settings_touch BEFORE UPDATE ON system_settings FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: usage_daily usage_daily_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER usage_daily_touch BEFORE UPDATE ON usage_daily FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: usage_hourly usage_hourly_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER usage_hourly_touch BEFORE UPDATE ON usage_hourly FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: usage_pending usage_pending_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER usage_pending_touch BEFORE UPDATE ON usage_pending FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: users users_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER users_touch BEFORE UPDATE ON users FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: verification_reports verification_reports_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER verification_reports_touch BEFORE UPDATE ON verification_reports FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: wallet_transactions wallet_transactions_append_only; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER wallet_transactions_append_only BEFORE DELETE OR UPDATE ON wallet_transactions FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();


--
-- Name: wallets wallets_touch; Type: TRIGGER; Schema: -; Owner: -
--

CREATE TRIGGER wallets_touch BEFORE UPDATE ON wallets FOR EACH ROW EXECUTE FUNCTION st_touch_updated_at();


--
-- Name: account_group_members account_group_members_group_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES account_groups(id);


--
-- Name: account_signal_exclusions account_signal_exclusions_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_signal_exclusions
    ADD CONSTRAINT account_signal_exclusions_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: account_suspects account_suspects_decided_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_suspects
    ADD CONSTRAINT account_suspects_decided_by_fkey FOREIGN KEY (decided_by) REFERENCES staff(id);


--
-- Name: account_suspects account_suspects_user_a_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_suspects
    ADD CONSTRAINT account_suspects_user_a_fkey FOREIGN KEY (user_a) REFERENCES users(id);


--
-- Name: account_suspects account_suspects_user_b_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY account_suspects
    ADD CONSTRAINT account_suspects_user_b_fkey FOREIGN KEY (user_b) REFERENCES users(id);


--
-- Name: acct_voucher_lines acct_voucher_lines_role_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_voucher_lines
    ADD CONSTRAINT acct_voucher_lines_role_fkey FOREIGN KEY (role) REFERENCES acct_subjects(role);


--
-- Name: acct_voucher_lines acct_voucher_lines_voucher_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_voucher_lines
    ADD CONSTRAINT acct_voucher_lines_voucher_id_fkey FOREIGN KEY (voucher_id) REFERENCES acct_vouchers(id) ON DELETE CASCADE;


--
-- Name: acct_vouchers acct_vouchers_day_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY acct_vouchers
    ADD CONSTRAINT acct_vouchers_day_fkey FOREIGN KEY (day) REFERENCES acct_days(day) ON DELETE CASCADE;


--
-- Name: agreement_signatures agreement_signatures_agreement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_signatures
    ADD CONSTRAINT agreement_signatures_agreement_id_fkey FOREIGN KEY (agreement_id) REFERENCES agreements(id);


--
-- Name: agreement_signatures agreement_signatures_render_params_sha256_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_signatures
    ADD CONSTRAINT agreement_signatures_render_params_sha256_fkey FOREIGN KEY (render_params_sha256) REFERENCES agreement_render_params(sha256);


--
-- Name: agreement_signatures agreement_signatures_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreement_signatures
    ADD CONSTRAINT agreement_signatures_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: agreements agreements_render_params_sha256_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY agreements
    ADD CONSTRAINT agreements_render_params_sha256_fkey FOREIGN KEY (render_params_sha256) REFERENCES agreement_render_params(sha256);


--
-- Name: api_key_disclosure_acks api_key_disclosure_acks_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_key_disclosure_acks
    ADD CONSTRAINT api_key_disclosure_acks_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: api_keys api_keys_project_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id);


--
-- Name: api_keys api_keys_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: asset_probe_tasks asset_probe_tasks_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_probe_tasks
    ADD CONSTRAINT asset_probe_tasks_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: asset_probe_tasks asset_probe_tasks_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_probe_tasks
    ADD CONSTRAINT asset_probe_tasks_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: asset_versions asset_versions_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY asset_versions
    ADD CONSTRAINT asset_versions_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: assets assets_current_version_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_current_version_fk FOREIGN KEY (current_version_id) REFERENCES asset_versions(id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: assets assets_endpoint_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_endpoint_id_fkey FOREIGN KEY (endpoint_id) REFERENCES official_endpoints(id);


--
-- Name: assets assets_pending_endpoint_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_pending_endpoint_id_fkey FOREIGN KEY (pending_endpoint_id) REFERENCES official_endpoints(id);


--
-- Name: assets assets_pending_version_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_pending_version_id_fkey FOREIGN KEY (pending_version_id) REFERENCES asset_versions(id);


--
-- Name: assets assets_platform_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_platform_id_fkey FOREIGN KEY (platform_id) REFERENCES supplier_platforms(id);


--
-- Name: assets assets_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY assets
    ADD CONSTRAINT assets_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: auto_actions auto_actions_checked_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_actions
    ADD CONSTRAINT auto_actions_checked_by_fkey FOREIGN KEY (checked_by) REFERENCES staff(id);


--
-- Name: auto_review_requests auto_review_requests_auto_action_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_review_requests
    ADD CONSTRAINT auto_review_requests_auto_action_id_fkey FOREIGN KEY (auto_action_id) REFERENCES auto_actions(id);


--
-- Name: auto_review_requests auto_review_requests_handler_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_review_requests
    ADD CONSTRAINT auto_review_requests_handler_id_fkey FOREIGN KEY (handler_id) REFERENCES staff(id);


--
-- Name: auto_review_requests auto_review_requests_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY auto_review_requests
    ADD CONSTRAINT auto_review_requests_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: bank_export_batches bank_export_batches_cancel_requested_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_batches
    ADD CONSTRAINT bank_export_batches_cancel_requested_by_fkey FOREIGN KEY (cancel_requested_by) REFERENCES staff(id);


--
-- Name: bank_export_batches bank_export_batches_canceled_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_batches
    ADD CONSTRAINT bank_export_batches_canceled_by_fkey FOREIGN KEY (canceled_by) REFERENCES staff(id);


--
-- Name: bank_export_batches bank_export_batches_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_batches
    ADD CONSTRAINT bank_export_batches_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: bank_export_items bank_export_items_batch_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_export_items
    ADD CONSTRAINT bank_export_items_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES bank_export_batches(id);


--
-- Name: bank_import_rows bank_import_rows_handled_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_import_rows
    ADD CONSTRAINT bank_import_rows_handled_by_fkey FOREIGN KEY (handled_by) REFERENCES staff(id);


--
-- Name: bank_import_rows bank_import_rows_import_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_import_rows
    ADD CONSTRAINT bank_import_rows_import_id_fkey FOREIGN KEY (import_id) REFERENCES bank_imports(id);


--
-- Name: bank_imports bank_imports_submitted_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_imports
    ADD CONSTRAINT bank_imports_submitted_by_fkey FOREIGN KEY (submitted_by) REFERENCES staff(id);


--
-- Name: bank_imports bank_imports_uploaded_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY bank_imports
    ADD CONSTRAINT bank_imports_uploaded_by_fkey FOREIGN KEY (uploaded_by) REFERENCES staff(id);


--
-- Name: buyer_bills buyer_bills_invoice_file_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_bills
    ADD CONSTRAINT buyer_bills_invoice_file_id_fkey FOREIGN KEY (invoice_file_id) REFERENCES files(id);


--
-- Name: buyer_bills buyer_bills_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_bills
    ADD CONSTRAINT buyer_bills_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: buyer_webhooks buyer_webhooks_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY buyer_webhooks
    ADD CONSTRAINT buyer_webhooks_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: catalog_gap_sellers catalog_gap_sellers_name_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY catalog_gap_sellers
    ADD CONSTRAINT catalog_gap_sellers_name_fkey FOREIGN KEY (name) REFERENCES catalog_gaps(name);


--
-- Name: catalog_gap_sellers catalog_gap_sellers_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY catalog_gap_sellers
    ADD CONSTRAINT catalog_gap_sellers_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: concentration_clearances concentration_clearances_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_clearances
    ADD CONSTRAINT concentration_clearances_buyer_id_fkey FOREIGN KEY (buyer_id) REFERENCES users(id);


--
-- Name: concentration_clearances concentration_clearances_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_clearances
    ADD CONSTRAINT concentration_clearances_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: concentration_whitelist concentration_whitelist_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_whitelist
    ADD CONSTRAINT concentration_whitelist_buyer_id_fkey FOREIGN KEY (buyer_id) REFERENCES users(id);


--
-- Name: concentration_whitelist concentration_whitelist_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_whitelist
    ADD CONSTRAINT concentration_whitelist_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: concentration_whitelist concentration_whitelist_statement_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY concentration_whitelist
    ADD CONSTRAINT concentration_whitelist_statement_fk FOREIGN KEY (statement_id) REFERENCES statements(id);


--
-- Name: contact_requests contact_requests_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY contact_requests
    ADD CONSTRAINT contact_requests_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: content_hit_view_requests content_hit_view_requests_applicant_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hit_view_requests
    ADD CONSTRAINT content_hit_view_requests_applicant_fkey FOREIGN KEY (applicant) REFERENCES staff(id);


--
-- Name: content_hit_view_requests content_hit_view_requests_hit_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hit_view_requests
    ADD CONSTRAINT content_hit_view_requests_hit_id_fkey FOREIGN KEY (hit_id) REFERENCES content_hits(id) ON DELETE CASCADE;


--
-- Name: content_hit_view_requests content_hit_view_requests_reviewer_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hit_view_requests
    ADD CONSTRAINT content_hit_view_requests_reviewer_fkey FOREIGN KEY (reviewer) REFERENCES staff(id);


--
-- Name: content_hits content_hits_api_key_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES api_keys(id);


--
-- Name: content_hits content_hits_hold_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_hold_by_fkey FOREIGN KEY (hold_by) REFERENCES staff(id);


--
-- Name: content_hits content_hits_reviewed_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_reviewed_by_fkey FOREIGN KEY (reviewed_by) REFERENCES staff(id);


--
-- Name: content_hits content_hits_risk_event_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_risk_event_id_fkey FOREIGN KEY (risk_event_id) REFERENCES risk_events(id);


--
-- Name: content_hits content_hits_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_hits
    ADD CONSTRAINT content_hits_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: content_safety_words content_safety_words_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY content_safety_words
    ADD CONSTRAINT content_safety_words_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: coupon_batches coupon_batches_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_batches
    ADD CONSTRAINT coupon_batches_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: coupon_batches coupon_batches_disabled_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_batches
    ADD CONSTRAINT coupon_batches_disabled_by_fkey FOREIGN KEY (disabled_by) REFERENCES staff(id);


--
-- Name: coupon_codes coupon_codes_batch_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_codes
    ADD CONSTRAINT coupon_codes_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES coupon_batches(id);


--
-- Name: coupon_codes coupon_codes_redeemed_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_codes
    ADD CONSTRAINT coupon_codes_redeemed_by_fkey FOREIGN KEY (redeemed_by) REFERENCES users(id);


--
-- Name: coupon_denials coupon_denials_batch_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_denials
    ADD CONSTRAINT coupon_denials_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES coupon_batches(id);


--
-- Name: coupon_denials coupon_denials_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY coupon_denials
    ADD CONSTRAINT coupon_denials_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: dispute_events dispute_events_dispute_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_events
    ADD CONSTRAINT dispute_events_dispute_id_fkey FOREIGN KEY (dispute_id) REFERENCES disputes(id);


--
-- Name: dispute_items dispute_items_dispute_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_items
    ADD CONSTRAINT dispute_items_dispute_id_fkey FOREIGN KEY (dispute_id) REFERENCES disputes(id);


--
-- Name: dispute_items dispute_items_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY dispute_items
    ADD CONSTRAINT dispute_items_entry_id_fkey FOREIGN KEY (entry_id) REFERENCES settlement_entries(id);


--
-- Name: disputes disputes_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disputes
    ADD CONSTRAINT disputes_buyer_id_fkey FOREIGN KEY (buyer_id) REFERENCES users(id);


--
-- Name: disputes disputes_resubmit_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disputes
    ADD CONSTRAINT disputes_resubmit_fk FOREIGN KEY (resubmit_of) REFERENCES disputes(id) NOT VALID;


--
-- Name: disputes disputes_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY disputes
    ADD CONSTRAINT disputes_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: egress_retired_routes egress_retired_routes_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY egress_retired_routes
    ADD CONSTRAINT egress_retired_routes_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: engine_sync_tasks engine_sync_tasks_depends_on_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY engine_sync_tasks
    ADD CONSTRAINT engine_sync_tasks_depends_on_fkey FOREIGN KEY (depends_on) REFERENCES engine_sync_tasks(id);


--
-- Name: engine_user_keys engine_user_keys_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY engine_user_keys
    ADD CONSTRAINT engine_user_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: fee_rebates fee_rebates_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY fee_rebates
    ADD CONSTRAINT fee_rebates_entry_id_fkey FOREIGN KEY (entry_id) REFERENCES settlement_entries(id);


--
-- Name: fee_rebates fee_rebates_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY fee_rebates
    ADD CONSTRAINT fee_rebates_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: identity_signals identity_signals_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_signals
    ADD CONSTRAINT identity_signals_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: identity_verification_events identity_verification_events_verification_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_verification_events
    ADD CONSTRAINT identity_verification_events_verification_id_fkey FOREIGN KEY (verification_id) REFERENCES identity_verifications(id);


--
-- Name: identity_verifications identity_verifications_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY identity_verifications
    ADD CONSTRAINT identity_verifications_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: income_auto_transfer_rules income_auto_transfer_rules_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_auto_transfer_rules
    ADD CONSTRAINT income_auto_transfer_rules_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: income_transfers income_transfers_absorbed_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_absorbed_statement_id_fkey FOREIGN KEY (absorbed_statement_id) REFERENCES statements(id);


--
-- Name: income_transfers income_transfers_statement_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_statement_fk FOREIGN KEY (statement_id) REFERENCES statements(id);


--
-- Name: income_transfers income_transfers_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY income_transfers
    ADD CONSTRAINT income_transfers_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: init_import_requests init_import_requests_requested_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY init_import_requests
    ADD CONSTRAINT init_import_requests_requested_by_fkey FOREIGN KEY (requested_by) REFERENCES staff(id);


--
-- Name: init_import_requests init_import_requests_reviewed_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY init_import_requests
    ADD CONSTRAINT init_import_requests_reviewed_by_fkey FOREIGN KEY (reviewed_by) REFERENCES staff(id);


--
-- Name: invoice_checks invoice_checks_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY invoice_checks
    ADD CONSTRAINT invoice_checks_statement_id_fkey FOREIGN KEY (statement_id) REFERENCES po_statements(id);


--
-- Name: invoice_profiles invoice_profiles_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY invoice_profiles
    ADD CONSTRAINT invoice_profiles_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: key_budget_scans key_budget_scans_api_key_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY key_budget_scans
    ADD CONSTRAINT key_budget_scans_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES api_keys(id);


--
-- Name: kyc_audits kyc_audits_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY kyc_audits
    ADD CONSTRAINT kyc_audits_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: kyc_audits kyc_audits_verification_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY kyc_audits
    ADD CONSTRAINT kyc_audits_verification_id_fkey FOREIGN KEY (verification_id) REFERENCES identity_verifications(id);


--
-- Name: listing_audits listing_audits_handled_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_audits
    ADD CONSTRAINT listing_audits_handled_by_fkey FOREIGN KEY (handled_by) REFERENCES staff(id);


--
-- Name: listing_audits listing_audits_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_audits
    ADD CONSTRAINT listing_audits_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_audits listing_audits_review_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_audits
    ADD CONSTRAINT listing_audits_review_id_fkey FOREIGN KEY (review_id) REFERENCES listing_reviews(id);


--
-- Name: listing_audits listing_audits_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_audits
    ADD CONSTRAINT listing_audits_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: listing_auto_retests listing_auto_retests_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_auto_retests
    ADD CONSTRAINT listing_auto_retests_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_metrics_history listing_metrics_history_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_metrics_history
    ADD CONSTRAINT listing_metrics_history_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_metrics listing_metrics_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_metrics
    ADD CONSTRAINT listing_metrics_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_overhead_stats listing_overhead_stats_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_overhead_stats
    ADD CONSTRAINT listing_overhead_stats_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_pause_notes listing_pause_notes_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_pause_notes
    ADD CONSTRAINT listing_pause_notes_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_price_rules listing_price_rules_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_price_rules
    ADD CONSTRAINT listing_price_rules_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_price_rules listing_price_rules_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_price_rules
    ADD CONSTRAINT listing_price_rules_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: listing_prices listing_prices_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_prices
    ADD CONSTRAINT listing_prices_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_reviews listing_reviews_asset_version_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_reviews
    ADD CONSTRAINT listing_reviews_asset_version_id_fkey FOREIGN KEY (asset_version_id) REFERENCES asset_versions(id);


--
-- Name: listing_reviews listing_reviews_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_reviews
    ADD CONSTRAINT listing_reviews_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_reviews listing_reviews_report_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_reviews
    ADD CONSTRAINT listing_reviews_report_fk FOREIGN KEY (verification_report_id) REFERENCES verification_reports(id);


--
-- Name: listing_trust_baselines listing_trust_baselines_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_trust_baselines
    ADD CONSTRAINT listing_trust_baselines_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: listing_trust_baselines listing_trust_baselines_report_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listing_trust_baselines
    ADD CONSTRAINT listing_trust_baselines_report_id_fkey FOREIGN KEY (report_id) REFERENCES verification_reports(id);


--
-- Name: listings listings_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: listings listings_current_price_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_current_price_fk FOREIGN KEY (current_price_id) REFERENCES listing_prices(id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: listings listings_last_report_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_last_report_fk FOREIGN KEY (last_report_id) REFERENCES verification_reports(id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: listings listings_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: listings listings_pending_version_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_pending_version_id_fkey FOREIGN KEY (pending_version_id) REFERENCES asset_versions(id);


--
-- Name: listings listings_po_item_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_po_item_id_fkey FOREIGN KEY (po_item_id) REFERENCES purchase_order_items(id);


--
-- Name: listings listings_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY listings
    ADD CONSTRAINT listings_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: market_model_stats market_model_stats_min_price_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_model_stats
    ADD CONSTRAINT market_model_stats_min_price_listing_id_fkey FOREIGN KEY (min_price_listing_id) REFERENCES listings(id);


--
-- Name: market_model_stats market_model_stats_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_model_stats
    ADD CONSTRAINT market_model_stats_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: market_price_daily market_price_daily_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_price_daily
    ADD CONSTRAINT market_price_daily_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: market_price_hourly market_price_hourly_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY market_price_hourly
    ADD CONSTRAINT market_price_hourly_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: messages messages_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY messages
    ADD CONSTRAINT messages_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: notify_settings notify_settings_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY notify_settings
    ADD CONSTRAINT notify_settings_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: payout_accounts payout_accounts_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY payout_accounts
    ADD CONSTRAINT payout_accounts_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: platform_ledgers platform_ledgers_account_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY platform_ledgers
    ADD CONSTRAINT platform_ledgers_account_code_fkey FOREIGN KEY (account_code) REFERENCES platform_accounts(code);


--
-- Name: playground_keys playground_keys_api_key_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY playground_keys
    ADD CONSTRAINT playground_keys_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES api_keys(id);


--
-- Name: playground_keys playground_keys_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY playground_keys
    ADD CONSTRAINT playground_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: po_availability_checks po_availability_checks_deduction_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_availability_checks
    ADD CONSTRAINT po_availability_checks_deduction_id_fkey FOREIGN KEY (deduction_id) REFERENCES po_deductions(id);


--
-- Name: po_availability_checks po_availability_checks_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_availability_checks
    ADD CONSTRAINT po_availability_checks_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_deductions po_deductions_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_deductions po_deductions_refund_payment_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_refund_payment_fk FOREIGN KEY (refund_payment_id) REFERENCES po_payments(id) NOT VALID;


--
-- Name: po_deductions po_deductions_statement_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_statement_fk FOREIGN KEY (statement_id) REFERENCES po_statements(id) NOT VALID;


--
-- Name: po_deductions po_deductions_supplier_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_deductions
    ADD CONSTRAINT po_deductions_supplier_id_fkey FOREIGN KEY (supplier_id) REFERENCES users(id);


--
-- Name: po_events po_events_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_events
    ADD CONSTRAINT po_events_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_grade_reviews po_grade_reviews_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_grade_reviews
    ADD CONSTRAINT po_grade_reviews_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_hold_consumed po_hold_consumed_deduction_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed
    ADD CONSTRAINT po_hold_consumed_deduction_id_fkey FOREIGN KEY (deduction_id) REFERENCES po_deductions(id);


--
-- Name: po_hold_consumed po_hold_consumed_recovery_ledger_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed
    ADD CONSTRAINT po_hold_consumed_recovery_ledger_id_fkey FOREIGN KEY (recovery_ledger_id) REFERENCES po_recovery_ledger(id);


--
-- Name: po_hold_consumed_review po_hold_consumed_review_deduction_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed_review
    ADD CONSTRAINT po_hold_consumed_review_deduction_id_fkey FOREIGN KEY (deduction_id) REFERENCES po_deductions(id);


--
-- Name: po_hold_consumed_review po_hold_consumed_review_recovery_ledger_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_hold_consumed_review
    ADD CONSTRAINT po_hold_consumed_review_recovery_ledger_id_fkey FOREIGN KEY (recovery_ledger_id) REFERENCES po_recovery_ledger(id);


--
-- Name: po_ledger po_ledger_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_ledger
    ADD CONSTRAINT po_ledger_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_payments po_payments_overdue_deduction_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_payments
    ADD CONSTRAINT po_payments_overdue_deduction_fk FOREIGN KEY (overdue_deduction_id) REFERENCES po_deductions(id) NOT VALID;


--
-- Name: po_payments po_payments_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_payments
    ADD CONSTRAINT po_payments_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_recovery_ledger po_recovery_ledger_deduction_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_recovery_ledger
    ADD CONSTRAINT po_recovery_ledger_deduction_id_fkey FOREIGN KEY (deduction_id) REFERENCES po_deductions(id);


--
-- Name: po_recovery_ledger po_recovery_ledger_supplier_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_recovery_ledger
    ADD CONSTRAINT po_recovery_ledger_supplier_id_fkey FOREIGN KEY (supplier_id) REFERENCES users(id);


--
-- Name: po_renewals po_renewals_draft_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_renewals
    ADD CONSTRAINT po_renewals_draft_po_id_fkey FOREIGN KEY (draft_po_id) REFERENCES purchase_orders(id);


--
-- Name: po_renewals po_renewals_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_renewals
    ADD CONSTRAINT po_renewals_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_sale_price_requests po_sale_price_requests_po_item_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_sale_price_requests
    ADD CONSTRAINT po_sale_price_requests_po_item_id_fkey FOREIGN KEY (po_item_id) REFERENCES purchase_order_items(id);


--
-- Name: po_statements po_statements_invoice_check_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_invoice_check_fk FOREIGN KEY (invoice_check_id) REFERENCES invoice_checks(id) NOT VALID;


--
-- Name: po_statements po_statements_payment_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_payment_id_fkey FOREIGN KEY (payment_id) REFERENCES po_payments(id);


--
-- Name: po_statements po_statements_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_statements po_statements_recovery_ded_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_recovery_ded_fk FOREIGN KEY (recovery_deduction_id) REFERENCES po_deductions(id) NOT VALID;


--
-- Name: po_statements po_statements_replaced_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_replaced_by_fkey FOREIGN KEY (replaced_by) REFERENCES po_statements(id);


--
-- Name: po_statements po_statements_supplier_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_supplier_id_fkey FOREIGN KEY (supplier_id) REFERENCES users(id);


--
-- Name: po_statements po_statements_supplier_invoice_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_statements
    ADD CONSTRAINT po_statements_supplier_invoice_fk FOREIGN KEY (supplier_invoice_id) REFERENCES po_supplier_invoices(id) NOT VALID;


--
-- Name: po_stmt_claims po_stmt_claims_ledger_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_stmt_claims
    ADD CONSTRAINT po_stmt_claims_ledger_id_fkey FOREIGN KEY (ledger_id) REFERENCES po_ledger(id);


--
-- Name: po_stmt_claims po_stmt_claims_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_stmt_claims
    ADD CONSTRAINT po_stmt_claims_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_stmt_claims po_stmt_claims_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_stmt_claims
    ADD CONSTRAINT po_stmt_claims_statement_id_fkey FOREIGN KEY (statement_id) REFERENCES po_statements(id);


--
-- Name: po_supplier_invoices po_supplier_invoices_last_check_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_last_check_fk FOREIGN KEY (last_check_id) REFERENCES invoice_checks(id) NOT VALID;


--
-- Name: po_supplier_invoices po_supplier_invoices_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: po_supplier_invoices po_supplier_invoices_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_statement_id_fkey FOREIGN KEY (statement_id) REFERENCES po_statements(id);


--
-- Name: po_supplier_invoices po_supplier_invoices_supplier_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY po_supplier_invoices
    ADD CONSTRAINT po_supplier_invoices_supplier_id_fkey FOREIGN KEY (supplier_id) REFERENCES users(id);


--
-- Name: project_billed_seq project_billed_seq_project_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY project_billed_seq
    ADD CONSTRAINT project_billed_seq_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id);


--
-- Name: project_budget_scans project_budget_scans_project_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY project_budget_scans
    ADD CONSTRAINT project_budget_scans_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id);


--
-- Name: projects projects_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY projects
    ADD CONSTRAINT projects_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: purchase_order_items purchase_order_items_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: purchase_order_items purchase_order_items_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: purchase_order_items purchase_order_items_platform_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_platform_listing_id_fkey FOREIGN KEY (platform_listing_id) REFERENCES listings(id);


--
-- Name: purchase_order_items purchase_order_items_po_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_po_id_fkey FOREIGN KEY (po_id) REFERENCES purchase_orders(id);


--
-- Name: purchase_order_items purchase_order_items_source_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_order_items
    ADD CONSTRAINT purchase_order_items_source_listing_id_fkey FOREIGN KEY (source_listing_id) REFERENCES listings(id);


--
-- Name: purchase_orders purchase_orders_agreement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_agreement_id_fkey FOREIGN KEY (agreement_id) REFERENCES agreements(id);


--
-- Name: purchase_orders purchase_orders_payout_account_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_payout_account_id_fkey FOREIGN KEY (payout_account_id) REFERENCES payout_accounts(id);


--
-- Name: purchase_orders purchase_orders_supplier_app_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_supplier_app_fk FOREIGN KEY (supplier_app_id) REFERENCES supplier_applications(id) NOT VALID;


--
-- Name: purchase_orders purchase_orders_supplier_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY purchase_orders
    ADD CONSTRAINT purchase_orders_supplier_id_fkey FOREIGN KEY (supplier_id) REFERENCES users(id);


--
-- Name: recharge_order_handoffs recharge_order_handoffs_order_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_order_handoffs
    ADD CONSTRAINT recharge_order_handoffs_order_id_fkey FOREIGN KEY (order_id) REFERENCES recharge_orders(id);


--
-- Name: recharge_orders recharge_orders_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_orders
    ADD CONSTRAINT recharge_orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: recharge_refunds recharge_refunds_order_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_refunds
    ADD CONSTRAINT recharge_refunds_order_id_fkey FOREIGN KEY (order_id) REFERENCES recharge_orders(id);


--
-- Name: recharge_refunds recharge_refunds_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_refunds
    ADD CONSTRAINT recharge_refunds_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: recharge_returns recharge_returns_order_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_returns
    ADD CONSTRAINT recharge_returns_order_id_fkey FOREIGN KEY (order_id) REFERENCES recharge_orders(id);


--
-- Name: recharge_returns recharge_returns_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY recharge_returns
    ADD CONSTRAINT recharge_returns_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: reconcile_diffs reconcile_diffs_run_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_diffs
    ADD CONSTRAINT reconcile_diffs_run_id_fkey FOREIGN KEY (run_id) REFERENCES reconcile_runs(id);


--
-- Name: reconcile_listing_gaps reconcile_listing_gaps_run_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY reconcile_listing_gaps
    ADD CONSTRAINT reconcile_listing_gaps_run_id_fkey FOREIGN KEY (run_id) REFERENCES reconcile_runs(id);


--
-- Name: referral_rewards referral_rewards_invitee_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY referral_rewards
    ADD CONSTRAINT referral_rewards_invitee_id_fkey FOREIGN KEY (invitee_id) REFERENCES users(id);


--
-- Name: referral_rewards referral_rewards_inviter_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY referral_rewards
    ADD CONSTRAINT referral_rewards_inviter_id_fkey FOREIGN KEY (inviter_id) REFERENCES users(id);


--
-- Name: related_party_links related_party_links_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY related_party_links
    ADD CONSTRAINT related_party_links_buyer_id_fkey FOREIGN KEY (buyer_id) REFERENCES users(id);


--
-- Name: related_party_links related_party_links_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY related_party_links
    ADD CONSTRAINT related_party_links_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: routing_prefs routing_prefs_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY routing_prefs
    ADD CONSTRAINT routing_prefs_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: seller_balances seller_balances_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_balances
    ADD CONSTRAINT seller_balances_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_case_holds seller_case_holds_case_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_case_holds
    ADD CONSTRAINT seller_case_holds_case_id_fkey FOREIGN KEY (case_id) REFERENCES seller_cases(id);


--
-- Name: seller_case_holds seller_case_holds_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_case_holds
    ADD CONSTRAINT seller_case_holds_entry_id_fkey FOREIGN KEY (entry_id) REFERENCES settlement_entries(id);


--
-- Name: seller_case_reviews seller_case_reviews_case_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_case_reviews
    ADD CONSTRAINT seller_case_reviews_case_id_fkey FOREIGN KEY (case_id) REFERENCES seller_cases(id);


--
-- Name: seller_cases seller_cases_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_cases
    ADD CONSTRAINT seller_cases_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: seller_cases seller_cases_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_cases
    ADD CONSTRAINT seller_cases_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_grade_history seller_grade_history_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_history
    ADD CONSTRAINT seller_grade_history_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_grade_overrides seller_grade_overrides_approver_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_approver_id_fkey FOREIGN KEY (approver_id) REFERENCES staff(id);


--
-- Name: seller_grade_overrides seller_grade_overrides_ended_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_ended_by_fkey FOREIGN KEY (ended_by) REFERENCES staff(id);


--
-- Name: seller_grade_overrides seller_grade_overrides_requested_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_requested_by_fkey FOREIGN KEY (requested_by) REFERENCES staff(id);


--
-- Name: seller_grade_overrides seller_grade_overrides_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grade_overrides
    ADD CONSTRAINT seller_grade_overrides_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_grades seller_grades_override_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grades
    ADD CONSTRAINT seller_grades_override_fk FOREIGN KEY (override_id) REFERENCES seller_grade_overrides(id) NOT VALID;


--
-- Name: seller_grades seller_grades_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_grades
    ADD CONSTRAINT seller_grades_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_invoice_checks seller_invoice_checks_invoice_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_invoice_checks
    ADD CONSTRAINT seller_invoice_checks_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES seller_invoices(id);


--
-- Name: seller_invoices seller_invoices_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_invoices
    ADD CONSTRAINT seller_invoices_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_invoices seller_invoices_settlement_request_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_invoices
    ADD CONSTRAINT seller_invoices_settlement_request_id_fkey FOREIGN KEY (settlement_request_id) REFERENCES settlement_requests(id);


--
-- Name: seller_ledgers seller_ledgers_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_ledgers
    ADD CONSTRAINT seller_ledgers_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: seller_profile_change_requests seller_profile_change_requests_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_profile_change_requests
    ADD CONSTRAINT seller_profile_change_requests_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: seller_profiles seller_profiles_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_profiles
    ADD CONSTRAINT seller_profiles_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: seller_settle_prefs seller_settle_prefs_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY seller_settle_prefs
    ADD CONSTRAINT seller_settle_prefs_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: sensitive_pi_consents sensitive_pi_consents_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY sensitive_pi_consents
    ADD CONSTRAINT sensitive_pi_consents_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: setting_change_requests setting_change_requests_key_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY setting_change_requests
    ADD CONSTRAINT setting_change_requests_key_fkey FOREIGN KEY (key) REFERENCES system_settings(key);


--
-- Name: settlement_entries settlement_entries_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entries
    ADD CONSTRAINT settlement_entries_buyer_id_fkey FOREIGN KEY (buyer_id) REFERENCES users(id);


--
-- Name: settlement_entries settlement_entries_reverses_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entries
    ADD CONSTRAINT settlement_entries_reverses_entry_id_fkey FOREIGN KEY (reverses_entry_id) REFERENCES settlement_entries(id);


--
-- Name: settlement_entries settlement_entries_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entries
    ADD CONSTRAINT settlement_entries_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: settlement_entries settlement_entries_statement_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entries
    ADD CONSTRAINT settlement_entries_statement_fk FOREIGN KEY (statement_id) REFERENCES statements(id);


--
-- Name: settlement_entry_actions settlement_entry_actions_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_entry_actions
    ADD CONSTRAINT settlement_entry_actions_entry_id_fkey FOREIGN KEY (entry_id) REFERENCES settlement_entries(id);


--
-- Name: settlement_requests settlement_requests_invoice_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_requests
    ADD CONSTRAINT settlement_requests_invoice_fk FOREIGN KEY (invoice_id) REFERENCES seller_invoices(id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: settlement_requests settlement_requests_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_requests
    ADD CONSTRAINT settlement_requests_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: settlement_reversal_splits settlement_reversal_splits_entry_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_reversal_splits
    ADD CONSTRAINT settlement_reversal_splits_entry_id_fkey FOREIGN KEY (entry_id) REFERENCES settlement_entries(id);


--
-- Name: settlement_reversal_splits settlement_reversal_splits_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY settlement_reversal_splits
    ADD CONSTRAINT settlement_reversal_splits_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: staff_identities staff_identities_linked_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_identities
    ADD CONSTRAINT staff_identities_linked_user_id_fkey FOREIGN KEY (linked_user_id) REFERENCES users(id);


--
-- Name: staff_identities staff_identities_staff_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_identities
    ADD CONSTRAINT staff_identities_staff_id_fkey FOREIGN KEY (staff_id) REFERENCES staff(id);


--
-- Name: staff_identities staff_identities_updated_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_identities
    ADD CONSTRAINT staff_identities_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES staff(id);


--
-- Name: staff_notifications staff_notifications_staff_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_notifications
    ADD CONSTRAINT staff_notifications_staff_id_fkey FOREIGN KEY (staff_id) REFERENCES staff(id);


--
-- Name: staff_todo_marks staff_todo_marks_staff_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY staff_todo_marks
    ADD CONSTRAINT staff_todo_marks_staff_id_fkey FOREIGN KEY (staff_id) REFERENCES staff(id);


--
-- Name: statement_concentration_reviews statement_concentration_reviews_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_concentration_reviews
    ADD CONSTRAINT statement_concentration_reviews_statement_id_fkey FOREIGN KEY (statement_id) REFERENCES statements(id);


--
-- Name: statement_concentration_reviews statement_concentration_reviews_whitelist_buyer_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_concentration_reviews
    ADD CONSTRAINT statement_concentration_reviews_whitelist_buyer_id_fkey FOREIGN KEY (whitelist_buyer_id) REFERENCES users(id);


--
-- Name: statement_late_disputes statement_late_disputes_resolved_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_late_disputes
    ADD CONSTRAINT statement_late_disputes_resolved_by_fkey FOREIGN KEY (resolved_by) REFERENCES staff(id);


--
-- Name: statement_late_disputes statement_late_disputes_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_late_disputes
    ADD CONSTRAINT statement_late_disputes_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: statement_late_disputes statement_late_disputes_statement_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statement_late_disputes
    ADD CONSTRAINT statement_late_disputes_statement_id_fkey FOREIGN KEY (statement_id) REFERENCES statements(id);


--
-- Name: statements statements_replaced_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statements
    ADD CONSTRAINT statements_replaced_by_fkey FOREIGN KEY (replaced_by) REFERENCES statements(id);


--
-- Name: statements statements_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY statements
    ADD CONSTRAINT statements_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: status_incident_updates status_incident_updates_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY status_incident_updates
    ADD CONSTRAINT status_incident_updates_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: status_incident_updates status_incident_updates_incident_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY status_incident_updates
    ADD CONSTRAINT status_incident_updates_incident_id_fkey FOREIGN KEY (incident_id) REFERENCES status_incidents(id);


--
-- Name: status_incidents status_incidents_created_by_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY status_incidents
    ADD CONSTRAINT status_incidents_created_by_fkey FOREIGN KEY (created_by) REFERENCES staff(id);


--
-- Name: supplier_app_events supplier_app_events_app_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_app_events
    ADD CONSTRAINT supplier_app_events_app_id_fkey FOREIGN KEY (app_id) REFERENCES supplier_applications(id);


--
-- Name: supplier_applications supplier_applications_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_applications
    ADD CONSTRAINT supplier_applications_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: supplier_platforms supplier_platforms_balance_key_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_platforms
    ADD CONSTRAINT supplier_platforms_balance_key_fk FOREIGN KEY (balance_key_asset_id) REFERENCES assets(id);


--
-- Name: supplier_platforms supplier_platforms_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_platforms
    ADD CONSTRAINT supplier_platforms_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: supplier_profiles supplier_profiles_app_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_profiles
    ADD CONSTRAINT supplier_profiles_app_id_fkey FOREIGN KEY (app_id) REFERENCES supplier_applications(id);


--
-- Name: supplier_profiles supplier_profiles_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY supplier_profiles
    ADD CONSTRAINT supplier_profiles_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: trial_credit_grants trial_credit_grants_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trial_credit_grants
    ADD CONSTRAINT trial_credit_grants_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: trust_appeal_events trust_appeal_events_appeal_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeal_events
    ADD CONSTRAINT trust_appeal_events_appeal_id_fkey FOREIGN KEY (appeal_id) REFERENCES trust_appeals(id);


--
-- Name: trust_appeals trust_appeals_arbiter_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_arbiter_id_fkey FOREIGN KEY (arbiter_id) REFERENCES staff(id);


--
-- Name: trust_appeals trust_appeals_handler_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_handler_fk FOREIGN KEY (handler_id) REFERENCES staff(id) NOT VALID;


--
-- Name: trust_appeals trust_appeals_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: trust_appeals trust_appeals_proposer_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_proposer_fk FOREIGN KEY (proposer_id) REFERENCES staff(id) NOT VALID;


--
-- Name: trust_appeals trust_appeals_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY trust_appeals
    ADD CONSTRAINT trust_appeals_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: upstream_cost_changes upstream_cost_changes_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY upstream_cost_changes
    ADD CONSTRAINT upstream_cost_changes_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: upstream_cost_changes upstream_cost_changes_platform_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY upstream_cost_changes
    ADD CONSTRAINT upstream_cost_changes_platform_id_fkey FOREIGN KEY (platform_id) REFERENCES supplier_platforms(id);


--
-- Name: upstream_cost_changes upstream_cost_changes_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY upstream_cost_changes
    ADD CONSTRAINT upstream_cost_changes_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: user_watchlists user_watchlists_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY user_watchlists
    ADD CONSTRAINT user_watchlists_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: users users_invited_by_fk; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY users
    ADD CONSTRAINT users_invited_by_fk FOREIGN KEY (invited_by) REFERENCES users(id) NOT VALID;


--
-- Name: verification_address_checks verification_address_checks_asset_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_address_checks
    ADD CONSTRAINT verification_address_checks_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES assets(id);


--
-- Name: verification_baselines verification_baselines_model_code_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_baselines
    ADD CONSTRAINT verification_baselines_model_code_fkey FOREIGN KEY (model_code) REFERENCES models_catalog(model_code);


--
-- Name: verification_probe_calls verification_probe_calls_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_probe_calls
    ADD CONSTRAINT verification_probe_calls_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: verification_probe_calls verification_probe_calls_report_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_probe_calls
    ADD CONSTRAINT verification_probe_calls_report_id_fkey FOREIGN KEY (report_id) REFERENCES verification_reports(id);


--
-- Name: verification_probe_calls verification_probe_calls_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_probe_calls
    ADD CONSTRAINT verification_probe_calls_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: verification_reports verification_reports_asset_version_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_reports
    ADD CONSTRAINT verification_reports_asset_version_id_fkey FOREIGN KEY (asset_version_id) REFERENCES asset_versions(id);


--
-- Name: verification_reports verification_reports_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_reports
    ADD CONSTRAINT verification_reports_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: verification_reports verification_reports_retest_of_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_reports
    ADD CONSTRAINT verification_reports_retest_of_fkey FOREIGN KEY (retest_of) REFERENCES verification_reports(id);


--
-- Name: verification_self_tests verification_self_tests_listing_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_self_tests
    ADD CONSTRAINT verification_self_tests_listing_id_fkey FOREIGN KEY (listing_id) REFERENCES listings(id);


--
-- Name: verification_self_tests verification_self_tests_seller_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY verification_self_tests
    ADD CONSTRAINT verification_self_tests_seller_id_fkey FOREIGN KEY (seller_id) REFERENCES users(id);


--
-- Name: wallet_transactions wallet_transactions_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY wallet_transactions
    ADD CONSTRAINT wallet_transactions_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: wallets wallets_user_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY wallets
    ADD CONSTRAINT wallets_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id);


--
-- Name: webhook_deliveries webhook_deliveries_webhook_id_fkey; Type: FK CONSTRAINT; Schema: -; Owner: -
--

ALTER TABLE ONLY webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_webhook_id_fkey FOREIGN KEY (webhook_id) REFERENCES buyer_webhooks(id);


--
-- PostgreSQL database dump complete
--



-- 以下由 genbaseline 按归档链执行后的目录补上（pg_dump 带不过来的部分）
DO $$ BEGIN
  EXECUTE format('ALTER FUNCTION st_drop_partition(text,text) SET search_path = %I, pg_temp', current_schema());
END $$;
REVOKE EXECUTE ON FUNCTION st_drop_partition(text,text) FROM PUBLIC;
-- 按执行当天建分区（与 0001_init / 20261112900001 一样调 st_ensure_partitions_all）
SELECT st_ensure_partitions_all();
