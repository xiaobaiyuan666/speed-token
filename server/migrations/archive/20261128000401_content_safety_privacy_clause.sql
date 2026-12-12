-- 内容安全的隐私告知（00 D74 第 14 条；05 D13 方案 B；个人信息保护法第 21 条委托处理）。
-- 协议补充条款 agreement_clauses 新增 content_safety：写明内容安全检查、受托方「内容安全服务商（阿里云）」、只传账号标识的 HMAC、
-- 未通过检查时加密保存该次内容 6 个月且不作争议证据。隐私政策正文用 {{clause.content_safety}} 引用（登记新版本时校验，account.RequiredClauses）。
-- 文案与 web/src/utils/legal.ts CONTENT_SAFETY_CLAUSE 一致（待律师复核）；运营已自行写过这个键的不覆盖。

SET LOCAL lock_timeout = '5s';

UPDATE system_settings
SET value = value || jsonb_build_object('content_safety', '【内容安全】为履行生成式人工智能服务提供者的内容管理义务，{{operator.name}}对你发送的请求内容和模型生成的内容进行内容安全检查：先由平台自有敏感词库在本地检查，必要时委托内容安全服务商（阿里云计算有限公司，阿里云 AI 安全护栏）检查。委托检查时只传送待检查的文本和你的账号标识的不可逆摘要（HMAC），不传送手机号、姓名等身份信息；服务商只为本次检查处理该内容。平台不保存请求和响应正文；内容未通过检查时，该次请求内容和截至中断时已生成的内容加密保存 6 个月，仅用于复核与依法处置，查看须经两名工作人员审批并留痕，期满删除（依法保全的除外），不用于争议裁决、模型训练或其他目的。（待律师复核）'::text), updated_at = now()
WHERE key = 'agreement_clauses' AND jsonb_typeof(value) = 'object' AND NOT (value ? 'content_safety');
