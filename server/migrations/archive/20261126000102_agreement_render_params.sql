-- 协议签署留痕补强（00 D71（10）；《法律与税务意见》第五节复核意见）：
-- 协议正文文件是模板，{{operator.*}}、{{clause.*}} 占位在读取时按系统设置 operator_entity、agreement_clauses 渲染
-- （account/legal.go RenderAgreement）。agreements.content_sha256 只是模板的哈希，证明不了用户签署时看到的文字。
-- 这里在签署时把「渲染参数」（运营主体 + 补充条款）快照下来：
--   agreement_render_params：按参数内容的 SHA-256 去重存一份快照（只追加）；
--   agreement_signatures.render_params_sha256：签署那一刻的参数快照哈希（触发器自动带上）。
-- 用户看到的文字 = RenderAgreement(content_sha256 对应的模板文件, render_params_sha256 对应的快照)，可以原样复现。
-- 注意：改 operator_entity / agreement_clauses 会立刻改变所有现行协议的展示文字，属于修改平台规则，
-- 须同时登记新版本协议并按《网络交易平台规则监督管理办法》第 12、13 条公示（一般 7 日、涉及收费等 15 日）；
-- 本表只保证留痕可复现，不替代版本与公示程序（系统设置的说明里写明）。

SET LOCAL lock_timeout = '5s';

CREATE TABLE agreement_render_params (
  sha256        TEXT PRIMARY KEY,                -- encode(sha256(params::text), 'hex')
  params        JSONB NOT NULL,                  -- {"operator": operator_entity, "clauses": agreement_clauses}
  first_used_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE agreement_render_params IS '00 D71（10）协议渲染参数快照（运营主体 + 补充条款），签署时去重写入，只追加；与模板文件一起可复现签署人看到的正文';
CREATE TRIGGER agreement_render_params_append_only BEFORE UPDATE OR DELETE ON agreement_render_params
  FOR EACH ROW EXECUTE FUNCTION st_forbid_update_delete();

ALTER TABLE agreement_signatures ADD COLUMN render_params_sha256 TEXT REFERENCES agreement_render_params(sha256);
COMMENT ON COLUMN agreement_signatures.render_params_sha256 IS '00 D71（10）：签署时的渲染参数快照（agreement_render_params）；本迁移之前的签署为空';

CREATE OR REPLACE FUNCTION st_agreement_signature_hash() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  p JSONB;
  h TEXT;
BEGIN
  IF NEW.content_sha256 IS NULL THEN
    SELECT COALESCE(a.content_sha256, f.sha256) INTO NEW.content_sha256
      FROM agreements a LEFT JOIN files f ON f.key = a.content_key
     WHERE a.id = NEW.agreement_id;
  END IF;
  IF NEW.render_params_sha256 IS NULL THEN
    p := jsonb_build_object(
      'operator', COALESCE((SELECT value FROM system_settings WHERE key = 'operator_entity'), '{}'::jsonb),
      'clauses',  COALESCE((SELECT value FROM system_settings WHERE key = 'agreement_clauses'), '{}'::jsonb));
    h := encode(sha256(convert_to(p::text, 'UTF8')), 'hex');
    INSERT INTO agreement_render_params (sha256, params) VALUES (h, p) ON CONFLICT (sha256) DO NOTHING;
    NEW.render_params_sha256 := h;
  END IF;
  RETURN NEW;
END $$;

UPDATE system_settings SET description = description
  || '。改动会立刻改变所有现行协议的展示文字：须同时登记新版本协议并按平台规则办法第 12、13 条提前公示（7 日；涉及收费等 15 日），不得直接改了就生效；签署时的取值另有快照（agreement_render_params）'
 WHERE key IN ('operator_entity', 'agreement_clauses') AND description NOT LIKE '%agreement_render_params%';
