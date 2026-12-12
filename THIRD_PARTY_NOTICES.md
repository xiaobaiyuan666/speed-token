# 第三方软件与数据声明

SpeedToken 的项目许可见 [LICENSE](LICENSE)。第三方组件的版权与许可见下列索引。表中链接指向对应版本的记录，编号可定位到随包提供的许可、版权、专利或 NOTICE 原文。相同文本合并收录，统一换行和行尾空白。

## 随源码提供的数据

| 内容 | 来源与范围 | 版权与许可 |
| --- | --- | --- |
| 模型参考价 | [LiteLLM v1.108.5](https://github.com/BerriAI/litellm/blob/v1.108.5/LICENSE) 价格表的部分记录和字段，见 [enginecost](server/internal/admin/enginecost/enginecost.go)。仅涵盖价格数据，不含企业版代码。 | © 2023 Berri AI · [MIT](LICENSES/litellm.txt) |
| o200k_base、cl100k_base | OpenAI tiktoken 词表 | © 2022 OpenAI, Shantanu Jain · [MIT](server/internal/platform/tokenizer/data/LICENSE-tiktoken) |
| DeepSeek V3 | DeepSeek-V3-0324 分词器 | © 2023 DeepSeek · [MIT](server/internal/platform/tokenizer/data/LICENSE-deepseek-v3) |
| 支付宝公开根证书 | [测试夹具](server/internal/platform/paychan/alipay/testdata/alipayRootCert.crt)，来源为 [smartwalle/alipay v3.2.31](https://github.com/smartwalle/alipay/blob/v3.2.31/alipayRootCert.crt) | 仅用于解析测试。上游代码的 MIT 声明见 [Go 许可索引](LICENSES/go.txt) |

分词数据的来源网址和 SHA-256 校验值见 [tokenizer.go](server/internal/platform/tokenizer/tokenizer.go)。该清单不涉及模型权重的授权。

## 服务端

[server/go.mod](server/go.mod) 声明 17 个直接依赖和 36 个间接依赖。[Go 许可索引](LICENSES/go.txt) 依据各版本模块目录中的文件整理。两个辅助工具的 go.mod 均未声明外部模块。

| 名称 | 版本 | 许可与声明 |
| --- | --- | --- |
| `github.com/alibabacloud-go/darabonba-openapi/v2` | `v2.2.4` | [Apache-2.0](LICENSES/go.txt#L7) |
| `github.com/alibabacloud-go/dysmsapi-20170525/v5` | `v5.6.0` | [Apache-2.0](LICENSES/go.txt#L8) |
| `github.com/alibabacloud-go/green-20220302/v3` | `v3.6.9` | [Apache-2.0](LICENSES/go.txt#L9) |
| `github.com/alibabacloud-go/kms-20160120/v3` | `v3.4.0` | [Apache-2.0](LICENSES/go.txt#L10) |
| `github.com/alibabacloud-go/tea` | `v1.5.2` | [Apache-2.0](LICENSES/go.txt#L11) |
| `github.com/aliyun/alibabacloud-oss-go-sdk-v2` | `v1.6.1` | [Apache-2.0](LICENSES/go.txt#L12) |
| `github.com/dlclark/regexp2` | `v1.11.5` | [MIT](LICENSES/go.txt#L13) |
| `github.com/jackc/pgx/v5` | `v5.7.6` | [MIT](LICENSES/go.txt#L14) |
| `github.com/prometheus/client_golang` | `v1.25.0` | [Apache-2.0，含 BSD-3-Clause 子组件](LICENSES/go.txt#L15) |
| `github.com/prometheus/client_model` | `v0.6.3` | [Apache-2.0](LICENSES/go.txt#L16) |
| `github.com/redis/go-redis/v9` | `v9.14.0` | [BSD-2-Clause](LICENSES/go.txt#L17) |
| `github.com/smartwalle/alipay/v3` | `v3.2.31` | [MIT](LICENSES/go.txt#L18) |
| `github.com/wechatpay-apiv3/wechatpay-go` | `v0.2.21` | [Apache-2.0](LICENSES/go.txt#L19) |
| `golang.org/x/crypto` | `v0.57.0` | [BSD-3-Clause](LICENSES/go.txt#L20) |
| `golang.org/x/sync` | `v0.23.0` | [BSD-3-Clause](LICENSES/go.txt#L21) |
| `golang.org/x/term` | `v0.46.0` | [BSD-3-Clause](LICENSES/go.txt#L22) |
| `golang.org/x/text` | `v0.42.0` | [BSD-3-Clause](LICENSES/go.txt#L23) |

## 前端

版本来自 [web/package.json](web/package.json) 和 [web/pnpm-lock.yaml](web/pnpm-lock.yaml)。[前端许可索引](LICENSES/web.txt) 记录锁文件中的 164 个包版本。许可标识取自已安装包的 package.json，合并打包的子组件另见各包原文。

### 运行时

| 名称 | 版本 | 许可与声明 |
| --- | --- | --- |
| `@arco-design/web-vue` | `2.59.0` | [MIT](LICENSES/web.txt#L7) |
| `dayjs` | `1.11.23` | [MIT](LICENSES/web.txt#L8) |
| `echarts` | `5.6.0` | [Apache-2.0，含 BSD-3-Clause 子组件](LICENSES/web.txt#L9) |
| `pinia` | `3.0.4` | [MIT](LICENSES/web.txt#L10) |
| `qrcode` | `1.5.4` | [MIT](LICENSES/web.txt#L11) |
| `vue` | `3.5.44` | [MIT](LICENSES/web.txt#L12) |
| `vue-echarts` | `7.0.3` | [MIT](LICENSES/web.txt#L13) |
| `vue-router` | `4.6.4` | [MIT](LICENSES/web.txt#L14) |

### 构建和类型检查

| 名称 | 版本 | 许可与声明 |
| --- | --- | --- |
| `@types/qrcode` | `1.5.6` | [MIT](LICENSES/web.txt#L18) |
| `@vitejs/plugin-vue` | `6.0.10` | [MIT](LICENSES/web.txt#L19) |
| `typescript` | `5.9.3` | [Apache-2.0](LICENSES/web.txt#L20) |
| `vite` | `7.3.8` | [MIT](LICENSES/web.txt#L21) |
| `vue-tsc` | `3.3.13` | [MIT](LICENSES/web.txt#L22) |

## 上游许可补充核对

### 阿里云 Go 模块

以下版本未附独立许可文件。锁定版本与官方标签逐文件比对，另将所有 Go 源文件、go.mod 和存在的 go.sum 与提供许可文件的上游修订比对。表中“源码与模块文件相同”表示这些文件逐字节一致。后续修订的声明单独列示，不能据此推定旧版已经获得同样的许可。

| 模块与锁定版本 | 锁定版本声明 | 上游补充材料 |
| --- | --- | --- |
| [alibabacloud-gateway-pop v0.0.8](https://github.com/alibabacloud-go/alibabacloud-gateway-pop/tree/v0.0.8) | 标签无声明 | [Apache-2.0](https://github.com/alibabacloud-go/alibabacloud-gateway-pop/blob/6c8c80bcd4132d00588e93afff1f2eb34d605f4b/LICENSE)，代码已变更，旧版许可待确认 |
| [darabonba-array v0.1.0](https://github.com/alibabacloud-go/darabonba-array/tree/v0.1.0) | 标签无声明 | [Apache-2.0](https://github.com/alibabacloud-go/darabonba-array/blob/ebd22053d6b22589c97d7ac032c1e5b9636d8841/LICENSE)，源码与模块文件相同 |
| [darabonba-encode-util v0.0.2](https://github.com/alibabacloud-go/darabonba-encode-util/tree/v0.0.2) | 标签无声明 | [Apache-2.0](https://github.com/alibabacloud-go/darabonba-encode-util/blob/83a290120838a2a34028049d2955b921994b35ce/LICENSE)，源码与模块文件相同 |
| [darabonba-map v0.0.2](https://github.com/alibabacloud-go/darabonba-map/tree/v0.0.2) | 标签无声明 | [Apache-2.0](https://github.com/alibabacloud-go/darabonba-map/blob/3ca535621a5ba89fd4f04c574517cf1a99510c61/LICENSE)，源码与模块文件相同 |
| [darabonba-signature-util v0.0.7](https://github.com/alibabacloud-go/darabonba-signature-util/tree/v0.0.7) | 标签无声明 | [Apache-2.0](https://github.com/alibabacloud-go/darabonba-signature-util/blob/bf6509f83a0d54da3d52abf35b35f6770f99d292/LICENSE)，源码与模块文件相同 |
| [darabonba-string v1.0.2](https://github.com/alibabacloud-go/darabonba-string/blob/v1.0.2/README.md) | README 声明 Apache-2.0 | [Apache-2.0](https://github.com/alibabacloud-go/darabonba-string/blob/d48fd84abbecef6443b542f00a746e04895ba747/LICENSE)，源码与模块文件相同 |
| [endpoint-util v1.1.0](https://github.com/alibabacloud-go/endpoint-util/blob/v1.1.0/README.md) | README 声明 Apache-2.0 | [Apache-2.0](https://github.com/alibabacloud-go/endpoint-util/blob/ad803784da1c3818b2eead117c4a1bc29b7d4161/LICENSE)，源码与模块文件相同 |

### 前端安装包

以下安装包未附独立许可文件。npm 注册表返回的完整性摘要与锁文件一致，右列链接指向该次发布的 gitHead 提交。对应文件及补充的标准 MIT 条款见 [前端许可索引](LICENSES/web.txt)。

| npm 版本记录 | 对应提交的声明 |
| --- | --- |
| [@esbuild/darwin-arm64@0.28.2](https://registry.npmjs.org/@esbuild/darwin-arm64/0.28.2) | [MIT](https://github.com/evanw/esbuild/blob/609683d892977362a0f99026cb74b96263d728a9/LICENSE.md)，另含 [xxhash 许可](https://github.com/evanw/esbuild/blob/609683d892977362a0f99026cb74b96263d728a9/internal/xxhash/LICENSE.txt) |
| [@rollup/rollup-darwin-arm64@4.68.2](https://registry.npmjs.org/@rollup/rollup-darwin-arm64/4.68.2) | [MIT](https://github.com/rollup/rollup/blob/41ee3267fa8723898804e83fdf135e623de35555/LICENSE.md) |
| [@vue/devtools-api@6.6.4](https://registry.npmjs.org/@vue/devtools-api/6.6.4) | [MIT](https://github.com/vuejs/vue-devtools/blob/df6ab6bb7791a7a525a97990de73b3ea5e9a1941/LICENSE) |
| [number-precision@1.6.0](https://registry.npmjs.org/number-precision/1.6.0) | [README](https://github.com/nefe/number-precision/blob/6e721680ca116b5b2c3c03db2b36ac57358cd595/README.md#license) 和 [package.json](https://github.com/nefe/number-precision/blob/6e721680ca116b5b2c3c03db2b36ac57358cd595/package.json) 声明 MIT，未附独立许可文件 |

## 分发前核对

- 仓库只记录上述五个 Go 模块的依赖版本、校验值和许可核对结果，不附带这五个模块的实现、编译产物或镜像。构建会另行获取依赖。分发包含这些模块的依赖包、二进制或镜像之前，仍需确认各锁定版本的许可，尤其是 alibabacloud-gateway-pop v0.0.8。
- 锁文件另列 50 个其他平台的 esbuild 和 Rollup 二进制包。它们未随本仓库分发，也未逐包核实。
- 本清单按源码依赖和随包文件整理，不包含私有美术素材，也不代表对商标、字体或运营方自备资源的授权。分发构建产物或部署前，请按实际目标平台复核编译器和运行时、容器镜像、系统软件、外部服务及新增资源的许可与声明。
