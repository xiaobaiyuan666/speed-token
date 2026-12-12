# 安全说明

[English](#security)

如发现可能影响用户、密钥或资金的问题，请通过 GitHub [提交私密报告](https://github.com/xiaobaiyuan666/speedtoken-oss/security/advisories/new)，或通过维护者公布的私密渠道联系。没有可用的私密渠道时，可先公开询问联系方式。请勿在公开问题、提交或截图中放入可利用的细节、真实令牌、个人信息或交易记录。

请说明受影响版本、触发条件、预期结果和实际影响。复现时请使用自己的隔离开发环境和虚构数据。

## 部署前检查

- 使用独立数据库、缓存、密钥和对象存储。替换开发证书，关闭模拟服务、开发开关和固定验证码。
- 审核网关、出口代理和管理后台的网络访问范围。数据库、缓存和引擎管理接口仅供内部服务访问。
- 为管理账号启用两步验证并按职责授权。使用独立凭据验证备份和恢复流程。
- 核对运营主体、服务条款、数据处理说明和对接渠道。示例价格、支付替身和开发协议均需重新配置。
- 仅发布经审核的源码。源码下载目录不得包含运行环境文件、密钥、用户上传、交易明细或日志。

## Security

[Report a vulnerability privately on GitHub](https://github.com/xiaobaiyuan666/speedtoken-oss/security/advisories/new). Include the affected version, conditions, expected behavior and impact. Use an isolated environment with fictional data. Keep sensitive details, credentials, personal information and transaction records out of public issues, commits and screenshots.

The quick start uses test credentials, mock services and reduced authentication checks. Keep it off the public internet. See the [preview limits](README.en.md#scope-of-this-preview) before evaluating deployment.
