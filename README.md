<div align="center">

<img src="web/public/favicon.svg" width="64" height="64" alt="SpeedToken">

# SpeedToken

**极速词元 · 自托管的模型 API 市场与网关**<br>
调用前比较各家报价，调用后逐笔对账。

SpeedToken 还在**试验阶段**。<br>
期待和你一起建设、长期维护这个项目。

[导览](docs/github/tour.md) · [快速开始](#快速开始) · [路线图](ROADMAP.md) · [共建](#参与共建) · [English](README.en.md)

</div>

![在线体验中，同一个问题分别发给两家供应商，逐栏显示回复、首字延迟、用量和费用](docs/github/compare.jpg)

上图把同一个问题发给两家模拟供应商。两边的用量相同，右侧的输入单价更高，但输出更便宜，整笔少付了 **¥0.000026**。[并排查看两张账单 →](docs/github/tour.md#逐笔对账)

## 界面预览

| [模型比价](docs/github/tour.md#选择模型) | [测试调用](docs/github/tour.md#测试调用) |
| :---: | :---: |
| ![模型市场的单价、供应数量和质量指标](docs/github/market.jpg) | ![快速开始中的测试结果、费用和接入示例](docs/github/first-call.jpg) |
| **[卖家收入](docs/github/tour.md#卖家中心)** | **[运营对账](docs/github/tour.md#管理端)** |
| ![卖出明细中的成交额、服务费和应结金额](docs/github/sales.jpg) | ![运行监控中的对账状态和差异记录](docs/github/reconciliation.jpg) |

[完整导览](docs/github/tour.md) · [手机端](docs/github/tour.md#手机端) · [官网](https://speedtoken.cn/) · [文档](https://speedtoken.cn/docs/) · [API 示例](#第一次调用)

截图来自独立的本地演示环境。账号、报价、支付和上游响应均为模拟数据，延迟与成功率仅供演示。

## 路线图

接下来，我们想让新用户在本地复现双供应商比价，补齐多人采购审批页面，并在收款账户上显示核验依据。

[查看路线图、验收条件和待讨论的方向 →](ROADMAP.md)

## 参与共建

欢迎用中文或英文[反馈问题、提出建议](https://github.com/xiaobaiyuan666/speedtoken-oss/issues/new/choose)。一段能复现计费差异的示例，或是对安装说明的一处修正，都很有帮助。

想长期维护某个模块，可以先在[已有讨论](https://github.com/xiaobaiyuan666/speedtoken-oss/issues)中看看大家的进展。提交改动前请阅读[贡献指南](CONTRIBUTING.md)，安全问题请[私下报告](SECURITY.md)。

## 核心能力

| 场景 | 可以做什么 |
| --- | --- |
| 比较供应商 | 按模型对比输入、输出单价与服务质量，区分实际调用和平台探测数据 |
| 控制路由 | 按项目分配密钥，指定卖家，配置优先级、权重和故障回退 |
| 接入上游 | 录入模型接口和密钥，导入分组，配置售价和代理，跟踪上架验真与持续抽检 |
| 核对账单 | 按请求 ID 查询用量、扣费与失败原因，核对网关计量与上游报告 |
| 管理交易 | 生成对账单，登记付款，导入银行回单，处理争议、部分退款与卖家收入冲正 |
| 运营自营模型 | 管理采购单、分批预付与额度，跟踪采购成本，区分自营和第三方挂牌 |

Go 服务负责账号、市场、网关、计量和账务。LiteLLM 处理上游模型调用，PostgreSQL 存储业务数据，Redis 提供缓存。Vue 3、TypeScript 和 Arco Design 构建买家工作台、卖家中心和管理端。

## 快速开始

> [!IMPORTANT]
> 本预览版仅供本地试用。请使用**全新的独立空库**。此版本的迁移校验值经过重新生成，不能直接连接已有站点的数据库或备份。开发环境使用模拟上游、支付与实名服务，请勿暴露到公网。

准备 Go 1.27、Node.js 24、pnpm 9.15.9、Python 3.10+、Make、Git、curl、PostgreSQL 客户端 `psql` 和带 Compose v2 的 Docker。容器需要通过 `host.docker.internal:18080` 访问宿主机 API。

### 1. 启动本地依赖

```sh
git clone https://github.com/xiaobaiyuan666/speedtoken-oss.git
cd speedtoken-oss
make setup
make up
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps
curl -fsS --retry 30 --retry-all-errors --retry-delay 2 --max-time 5 http://127.0.0.1:14000/health/liveliness
```

`make setup` 只在首次运行时需要，会生成配对的 `server/.env` 和 `deploy/.env`。首次拉取镜像可能需要几分钟。等两个 PostgreSQL 服务健康、最后一条命令返回成功后再继续。遇到问题先看[常见问题](#常见问题)。

### 2. 跑通一笔模拟交易

在一次性的开发环境中运行以下两条命令。脚本自动建表、导入样例、申请本地验真密钥并启动 API、worker 和 probe。测试会修改审批设置并跳过管理端两步验证，请勿与手动启动的进程混用。

```sh
python3 verify/e2e.py up
python3 verify/e2e.py run a b c d
```

一次执行全部四个步骤。脚本创建买家与卖家、上架三个测试模型、模拟充值、创建密钥并发起流式与非流式请求。末尾出现四项 `PASS` 表示调用和记账检查通过。结果保存在 `server/var/log/e2e-result.json`。

### 3. 打开工作台

保留上述进程，在项目根目录另开终端。

```sh
cd web
pnpm install --frozen-lockfile
pnpm dev
```

打开[模型市场](http://127.0.0.1:15173/hall)。用虚构手机号[注册测试账号](http://127.0.0.1:15173/register)，开发验证码取自 `server/.env` 的 `ST_DEV_SMS_CODE`。在[钱包](http://127.0.0.1:15173/wallet)模拟充值后，进入[快速开始](http://127.0.0.1:15173/start)创建密钥并测试调用，再到[用量明细](http://127.0.0.1:15173/buy/usage)查看账单。

体验结束后停止前端，在项目根目录执行 `python3 verify/e2e.py down` 和 `make down`。数据卷会保留。

<details>
<summary>手动开发模式 · 不创建模拟交易</summary>

在独立环境完成第 1 步后执行 `make -C server migrate seed`。开发样例只有模型目录，没有在售挂牌。先在 `server/.env` 配置专用、限额的 `ST_VERIFY_INTERNAL_KEY`，否则探测进程虽然能启动，却无法通过引擎验真。详见[服务端说明](server/README.md)。分别在三个终端运行以下命令，再按第 3 步启动前端。

```sh
make -C server run-api
make -C server run-worker
make -C server run-probe
```

[管理端](http://127.0.0.1:15173/admin/login)账号为 `admin`，初始密码来自 `server/.env` 的 `ST_SEED_ADMIN_PASSWORD`。首次登录按提示绑定验证器。可通过 [API 健康检查](http://127.0.0.1:18080/healthz)确认启动状态。

</details>

## 常见问题

<details>
<summary>第一次启动时，健康检查一直失败怎么办？</summary>

在项目根目录运行以下命令，分别查看容器状态和引擎最近的启动记录。

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml ps -a
docker compose --env-file deploy/.env -f deploy/docker-compose.yml logs --tail 50 litellm
```

确认两个数据库都健康，`deploy/litellm/config.yaml` 能作为文件挂载。API 启动后，再检查容器能否访问宿主机的 `host.docker.internal:18080`。日志仅在本机查看，反馈时请摘录脱敏后的错误信息。

</details>

<details>
<summary>为什么市场里没有模型，或者同一模型只有一家报价？</summary>

手动执行 `seed` 只建目录。要体验在售模型，请在全新的演示环境按第 2 步一次运行 A 到 D，确认四项都通过。默认只有一家卖家，可在「在线体验」里对比 `gpt-4o` 和 `gpt-4.1`。[导览](docs/github/tour.md#对比两条线路)另外准备了第二家卖家。

</details>

<details>
<summary>为什么不能用自己的买家密钥测试自己上架的模型？</summary>

网关会排除当前账号出售的挂牌。请用另一个测试账号下单。按请求 ID 查买家账单，再到提供该挂牌的卖家账号查看卖出明细。

</details>

<details>
<summary>重新启动要再执行 make setup 吗？</summary>

首次生成的两份配置需要配套使用。`make setup` 会保留已有文件并停止。正常重启请沿用原配置执行 `make up`，依赖就绪后再启动之前使用的进程。不要把现有站点的数据卷或备份接入演示环境。

</details>

## 第一次调用

将本地测试账号生成的密钥放入环境变量 `SPEEDTOKEN_API_KEY`。先查当前密钥可以使用的模型。示例使用模拟交易创建的 `gpt-4o` 挂牌，实际模型名以列表为准。

```sh
BASE_URL=http://127.0.0.1:18080/v1
curl -fsS "$BASE_URL/models" -H "Authorization: Bearer $SPEEDTOKEN_API_KEY"

curl -fsS "$BASE_URL/chat/completions" \
  -H "Authorization: Bearer $SPEEDTOKEN_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"你好"}],"max_tokens":64}'
```

| 用途 | 接口 |
| --- | --- |
| 对话与生成 | `POST /v1/chat/completions`、`POST /v1/responses` |
| Anthropic 消息 | `POST /v1/messages`、`POST /v1/messages/count_tokens` |
| 向量与重排 | `POST /v1/embeddings`、`POST /v1/rerank` |
| 模型与账务查询 | `GET /v1/models`、`GET /v1/credits`、`GET /v1/usage`、`GET /v1/generation` |

具体字段和鉴权方式见 [OpenAPI 3.1](web/public/openapi.json)。当前实现覆盖表中的接口，模型能力取决于对应挂牌。请求会发送给所选供应商及其上游，请使用无敏感信息的测试内容。

## 版本范围

- 普通个人及企业实名核验、银行账户核验与发票自动查验还需要生产渠道适配。账户信息匹配不能替代银行确认。
- 部分多人采购审批操作目前只有管理 API，后台页面尚未覆盖完整流程。真实付款需要财务处理。
- 本仓库提供本地开发环境。正式部署前请另行准备运营信息、协议、密钥、真实服务商和生产配置，参阅[安全说明](SECURITY.md)。

## 本地开发

| 命令 | 用途 |
| --- | --- |
| `make check` | 配置生成测试、Go 静态检查、生成类型校验与前端测试 |
| `make test` | 加跑 Go 测试。数据库与缓存用例需要隔离的 PostgreSQL 和 Redis |
| `make -C server test-integration` | 对本地 LiteLLM 与模拟上游运行集成测试，先按[服务端说明](server/README.md)指定开发环境文件 |
| `make build` | 构建服务端与前端 |

[前端开发](web/README.md) · [服务端开发](server/README.md) · [贡献指南](CONTRIBUTING.md) · [安全报告](SECURITY.md)

## 许可证

原创代码使用 [GNU AGPL v3](LICENSE)（`AGPL-3.0-only`）。如修改程序并通过网络向用户提供交互服务，请按[第 13 条](https://www.gnu.org/licenses/agpl-3.0.html#section13)向这些用户显著提供免费获取该运行版本完整对应源码的方式。第三方组件及数据见[第三方声明](THIRD_PARTY_NOTICES.md)。

可用 `make web-release SOURCE_ARCHIVE=/path/to/speedtoken-source.tar.gz` 把对应源码复制到 `web/dist/source.tar.gz` 并显示页脚链接，也可指定 `VITE_SOURCE_URL`。请使用与运行版本一致的源码，排除凭据和业务数据，并验证访客无需登录即可下载。
