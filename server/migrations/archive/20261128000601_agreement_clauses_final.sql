-- 协议补充条款定稿（00 A410，2026-11-21）：上线首批协议登记时按 agreement_clauses 快照渲染，
-- 条款文案里的「（待律师复核）」「（待律师、税务师复核）」草稿标记会原样进入正式协议，这里去掉。
-- 只改仍等于迁移写入的原值的键（运营已在「系统设置 → 法务」改过的不动）；说明文字里的「待律师复核」一并去掉。
-- 已登记的协议版本按各自快照渲染（00 D71（10）），不受影响。文案与 web/src/utils/legal.ts CONTENT_SAFETY_CLAUSE 一致。

SET LOCAL lock_timeout = '5s';

UPDATE system_settings SET value = jsonb_set(value, '{ai_content_label}', to_jsonb('【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。'::text)), updated_at = now()
 WHERE key = 'agreement_clauses' AND value->>'ai_content_label' = '【AI 生成内容标识】本平台通过 API 返回的是模型原始输出，不添加显式标识；平台网页端（Playground、试调）展示的模型输出标注「内容由 AI 生成」。你将生成内容向公众传播或据此对外提供服务的，应依照《人工智能生成合成内容标识办法》自行添加标识，并依法办理备案或登记。（待律师复核）';

UPDATE system_settings SET value = jsonb_set(value, '{tax_reporting}', to_jsonb('【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。'::text)), updated_at = now()
 WHERE key = 'agreement_clauses' AND value->>'tax_reporting' = '【涉税信息报送】依照《互联网平台企业涉税信息报送规定》（国务院令第 810 号），{{operator.name}}将按规定向主管税务机关报送平台内经营者及从业人员的身份信息和收入信息。该处理属于为履行法定义务所必需（个人信息保护法第十三条第一款第（三）项），无需另行取得你的同意。（待律师、税务师复核）';

UPDATE system_settings SET value = jsonb_set(value, '{sensitive_pi}', to_jsonb('【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。'::text)), updated_at = now()
 WHERE key = 'agreement_clauses' AND value->>'sensitive_pi' = '【敏感个人信息】实名认证所需的身份证件号码、证件影像，以及收款账户的银行账号属于敏感个人信息，{{operator.name}}在你单独同意后处理，并委托核验服务商（身份核验、银行账户核验类服务商）完成核验。（待律师复核）';

UPDATE system_settings SET value = jsonb_set(value, '{content_safety}', to_jsonb('【内容安全】为履行生成式人工智能服务提供者的内容管理义务，{{operator.name}}对你发送的请求内容和模型生成的内容进行内容安全检查：先由平台自有敏感词库在本地检查，必要时委托内容安全服务商（阿里云计算有限公司，阿里云 AI 安全护栏）检查。委托检查时只传送待检查的文本和你的账号标识的不可逆摘要（HMAC），不传送手机号、姓名等身份信息；服务商只为本次检查处理该内容。平台不保存请求和响应正文；内容未通过检查时，该次请求内容和截至中断时已生成的内容加密保存 6 个月，仅用于复核与依法处置，查看须经两名工作人员审批并留痕，期满删除（依法保全的除外），不用于争议裁决、模型训练或其他目的。'::text)), updated_at = now()
 WHERE key = 'agreement_clauses' AND value->>'content_safety' = '【内容安全】为履行生成式人工智能服务提供者的内容管理义务，{{operator.name}}对你发送的请求内容和模型生成的内容进行内容安全检查：先由平台自有敏感词库在本地检查，必要时委托内容安全服务商（阿里云计算有限公司，阿里云 AI 安全护栏）检查。委托检查时只传送待检查的文本和你的账号标识的不可逆摘要（HMAC），不传送手机号、姓名等身份信息；服务商只为本次检查处理该内容。平台不保存请求和响应正文；内容未通过检查时，该次请求内容和截至中断时已生成的内容加密保存 6 个月，仅用于复核与依法处置，查看须经两名工作人员审批并留痕，期满删除（依法保全的除外），不用于争议裁决、模型训练或其他目的。（待律师复核）';

UPDATE system_settings SET description = replace(description, '00 D71 协议补充条款文案（待律师复核）', '00 D71 协议补充条款文案')
 WHERE key = 'agreement_clauses';
