-- 两个运营主体与法律、税务口径的产品落地（00 D71；《法律与税务意见》第五节「可直接做」各项）。
--
-- （1）operator_entity：运营主体（00 D71（1）主体分工）。境内站唯一的签约、收款、开票主体是示例网络科技有限公司；
--      香港公司不进系统配置（admin 校验拒绝境外主体）。协议正文的 {{operator.*}} 占位、公开接口 GET /api/agreements/operator、
--      对账单 / 账单抬头、卖家向平台开票的购买方（platform_invoice_info 名称、税号留空时回落到这里）都读它。
--      全称按 D71 预填；统一社会信用代码、住所、联系方式由运营在「系统设置」填写（待填）。
-- （2）agreement_clauses：协议补充条款文案（AI 生成内容标识、涉税信息报送告知、敏感个人信息单独同意的说明）。
--      条款文字须持证律师复核（待复核），所以不写死在代码里：协议正文用 {{clause.*}} 占位引用，运营改设置即可。
-- （3）协议签署留痕（网络交易平台规则监督管理办法第 16 条；合同编通则解释第 10 条：只有勾选不足以证明尽到提示义务）：
--      agreements.content_sha256 = 正文文件的 SHA-256（登记版本时从 files 取；存量从 files 回填）；
--      agreement_signatures 加 content_sha256（签署时那一版正文的哈希，触发器自动带上）与 summary_version（页面展示的协议摘要版本，前端随签署提交）。
-- （4）sensitive_pi_consents：敏感个人信息单独同意记录（个人信息保护法第 28、29 条；网络交易监督管理办法第 13 条）。
--      实名页、收款账户页提交前弹窗同意后写一行：场景、同意文本版本、时间、IP、UA。只追加，不改不删
--      （撤回同意另记一行 withdrawn = true，本期界面不提供撤回入口，走客服）。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('operator_entity',
   '{"name":"示例网络科技有限公司","uscc":"","address":"","phone":"","email":""}',
   '00 D71（1）运营主体：境内站唯一的签约方、收款方、开票方（示例网络科技有限公司）。name 全称、uscc 统一社会信用代码、address 住所、phone 联系电话、email 联系邮箱；协议正文 {{operator.*}}、对账单与账单抬头、平台开票信息都读这里。香港公司不填入（校验拒绝境外主体）。统一社会信用代码、住所、联系方式待填'),
  ('agreement_clauses',
   '{"ai_content_label":"【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。（待律师复核）","tax_reporting":"【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。（待律师、税务师复核）","sensitive_pi":"【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。（待律师复核）"}',
   '00 D71 协议补充条款文案（待律师复核）：ai_content_label AI 生成内容标识条款（用户服务协议）、tax_reporting 涉税信息报送告知（卖家协议、隐私政策）、sensitive_pi 敏感个人信息说明（隐私政策）。协议正文用 {{clause.键名}} 引用，条款里可再用 {{operator.name}}')
ON CONFLICT (key) DO NOTHING;

-- （3）协议版本哈希与签署留痕
ALTER TABLE agreements ADD COLUMN content_sha256 TEXT;
COMMENT ON COLUMN agreements.content_sha256 IS '00 D71：协议正文文件的 SHA-256（files.sha256）；开发环境 seed 的占位正文没有 files 行，为空';
UPDATE agreements a SET content_sha256 = f.sha256 FROM files f WHERE f.key = a.content_key AND a.content_sha256 IS NULL;

ALTER TABLE agreement_signatures
  ADD COLUMN content_sha256  TEXT,
  ADD COLUMN summary_version TEXT CHECK (summary_version IS NULL OR length(summary_version) BETWEEN 1 AND 32);
COMMENT ON COLUMN agreement_signatures.content_sha256 IS '00 D71：签署的那一版正文的 SHA-256（插入时触发器从 agreements 带上）';
COMMENT ON COLUMN agreement_signatures.summary_version IS '00 D71：签署时页面展示的协议摘要（重点条款提示）版本；旧记录为空';
UPDATE agreement_signatures s SET content_sha256 = a.content_sha256 FROM agreements a WHERE a.id = s.agreement_id AND s.content_sha256 IS NULL;

CREATE OR REPLACE FUNCTION st_agreement_signature_hash() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.content_sha256 IS NULL THEN
    SELECT COALESCE(a.content_sha256, f.sha256) INTO NEW.content_sha256
      FROM agreements a LEFT JOIN files f ON f.key = a.content_key
     WHERE a.id = NEW.agreement_id;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER agreement_signatures_hash BEFORE INSERT ON agreement_signatures FOR EACH ROW EXECUTE FUNCTION st_agreement_signature_hash();

-- （4）敏感个人信息单独同意
CREATE TABLE sensitive_pi_consents (
  id           BIGINT PRIMARY KEY,
  user_id      BIGINT NOT NULL REFERENCES users(id),
  scene        SMALLINT NOT NULL CHECK (scene IN (1, 2)), -- 1 实名认证 2 收款账户
  version      TEXT NOT NULL CHECK (length(version) BETWEEN 1 AND 32), -- 弹窗同意文本的版本
  withdrawn    BOOLEAN NOT NULL DEFAULT false,
  consented_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  ip           INET,
  user_agent   TEXT
);
COMMENT ON TABLE sensitive_pi_consents IS '00 D71（8）敏感个人信息单独同意（个人信息保护法第 28、29 条）：实名页、收款账户页提交前弹窗同意的记录，只追加';
CREATE INDEX sensitive_pi_consents_user_idx ON sensitive_pi_consents (user_id, scene, consented_at DESC);

COMMENT ON TABLE gateway_rejections IS 'D58 T-B5 网关鉴权阶段被拒、已认出 Key 的请求（拒绝日志，含 IP、请求 ID；00 D71（8）起保留 190 天）；鉴权之后的拒绝在 usage_records（未计费·拦截）';
