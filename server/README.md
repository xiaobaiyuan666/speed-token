# SpeedToken 服务端

需要 Go 1.27。先按[根目录说明](../README.md)准备开发配置和依赖服务。以下命令在 `server/` 下运行。

| 命令 | 工作内容 |
| --- | --- |
| `make build` | 构建 `bin/speedtoken` |
| `make migrate` | 在空库应用内嵌基线，按顺序运行后续迁移并校验已执行记录 |
| `make seed` | 载入开发用管理员、模型、端点、费率及协议样例 |
| `make run-api` | 提供控制台、管理端与模型 API |
| `make run-worker` | 执行定时任务和引擎同步队列 |
| `make run-probe` | 运行上游探测与验证 |
| `make test` | 运行 Go 测试。请使用隔离的 PostgreSQL 和 Redis，缺少依赖时部分测试会跳过 |
| `make test-integration` | 使用隔离的开发库、LiteLLM 和模拟上游，串行检查引擎、账号、后台、挂牌、计费、网关及验真 |
| `make tsgen-check` | 检查前端生成类型与 Go 响应定义一致 |

同时运行 worker 和 probe 时，本地 Make 目标分别使用 18091、18092 端口提供健康检查。可在启动命令中单独设置 `ST_HEALTH_ADDR` 覆盖。

集成测试需要项目的本地开发栈。在 `server/` 执行 `ST_ENV_FILE="$PWD/.env" make test-integration`。用例会创建测试账号、密钥与挂牌，切勿指向生产环境。确认输出包括 8 个通过的顶层用例。缺少引擎或数据库时会出现 `SKIP`，此时不能视为联调通过。

探测进程通过引擎验真需要 `ST_VERIFY_INTERNAL_KEY`，请使用专用且有预算限制的引擎密钥。只在独立的本地测试环境中，也可在 LiteLLM 就绪后用 `python3 verify/e2e.py up` 从项目根目录申请验真密钥并启动三个进程。此命令会执行迁移和开发种子初始化，测试进程会跳过管理员两步验证。请勿与手动启动的进程混用。用 `python3 verify/e2e.py down` 停止这些进程。

## 代码导航

程序入口在 `cmd/speedtoken`。业务模块通过 `internal/app/wiring` 注册路由与任务。通用配置、数据库、金额、加密、审计和消息队列实现集中在 `internal/platform`。

模型调用主要涉及 `gateway`、`engine` 和 `egress`。出口代理由本地 Compose 单独启动。支付、余额、计费、结算和争议分别由 `payment`、`wallet`、`billing`、`settlement` 和 `dispute` 处理。金额的单位以接口字段为准，`*_micros` 表示微元。

## 数据与配置

迁移基线和历史文件位于 `migrations/baseline` 与 `migrations/archive`。请为结构变化新增迁移，保留已发布文件及校验值。迁移不匹配时先确认发行版本和数据库，切勿手工改写已执行记录。

开发环境使用 `.env`，已设置的进程环境变量优先。请勿将测试进程指向生产数据库或缓存。管理员初次登录按页面提示绑定验证器，真实环境请单独准备密钥管理与运营配置。
