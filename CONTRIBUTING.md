# 参与建设与维护

SpeedToken 还在试验阶段。第一次试用时遇到的问题，往往最值得写下来。欢迎用中文或英文参与。

[路线图](ROADMAP.md) · [反馈与建议](https://github.com/xiaobaiyuan666/speedtoken-oss/issues/new/choose) · [English](#contributing)

- **试用反馈**　写下使用的版本、操作步骤、预期和实际结果。示例请用虚构数据，安全问题按[安全说明](SECURITY.md)私下报告。
- **第一次提交**　可以从[图文导览](docs/github/tour.md)挑一步复现，修订说明，或为某个计费场景加一条测试。
- **持续维护**　如果你愿意跟进某个上游适配、页面或测试模块，欢迎在仓库的 Issues 里介绍你熟悉的场景和想负责的范围。也可以先从复现问题、评审改动和验证修复开始。

## 提交改动

请先阅读[启动说明](README.md#快速开始)。较大的改动建议先开 Issue 讨论，避免重复工作。

1. 每个改动集中解决一个问题。涉及资金、权限、计量或异步重试时，请补上失败和重复请求场景的测试。
2. 请保留既有 API 和迁移的兼容性。修改响应类型后运行 `make -C server tsgen`，连同生成文件一起检查。
3. 文档改动请检查链接和示例。代码改动在隔离环境运行 `make test`（已包含 `make check`）和 `make build`。数据库或缓存不可用时，部分用例会跳过。请注明未执行或跳过的检查及原因。页面调整请附桌面和手机效果，使用虚构数据。
4. 注释用于说明业务约束、异常处理及设计原因。请勿写入私人路径、账号、客户数据、内部工单或调试记录。

提交前请确认有权在本项目的 [AGPL-3.0-only](LICENSE) 条件下提供贡献。引入外部代码、词表或素材时，请标明来源、版本和许可，并同步更新第三方声明。

## Contributing

SpeedToken is experimental. Contributions in English or Chinese are welcome.

1. Pick a step in the [tour](docs/github/tour.en.md) or a task on the [roadmap](ROADMAP.en.md). For a larger change or ongoing maintenance, [open an issue](https://github.com/xiaobaiyuan666/speedtoken-oss/issues/new/choose) with your use case and proposed scope. [Report security issues privately](SECURITY.md#security).
2. Keep changes focused and preserve API and migration compatibility. Run `make -C server tsgen` after changing response types. Include failure and duplicate-request tests for billing, permission and retry changes.
3. Check links and examples for documentation changes. For code, run `make test` (includes `make check`) and `make build` in an isolated environment. Some tests skip when PostgreSQL or Redis is unavailable. State what you ran, what you skipped and why. Include desktop and mobile screenshots with fictional data for UI changes.
4. Keep secrets, private paths and customer data out of patches and attachments. Confirm you can contribute under [AGPL-3.0-only](LICENSE) and record the source, version and license of new third-party materials in the [notices](THIRD_PARTY_NOTICES.md).
