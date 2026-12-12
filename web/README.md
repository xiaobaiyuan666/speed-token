# SpeedToken 前端

使用 Node.js 24 与 pnpm 9.15.9。在此目录安装依赖并启动开发服务器。

```sh
pnpm install --frozen-lockfile
pnpm dev
```

开发服务器监听 `127.0.0.1:15173`，将 `/api`、`/v1` 代理至本机的 `18080` 端口。运行 `pnpm test` 执行测试，`pnpm build` 会先检查类型，再构建至 `dist/`。静态服务器应提供前端路由回退，并单独托管 API、源码下载和静态资源。

## 目录约定

- `src/router` 管理路由和登录守卫，`src/layouts` 管理游客、买家、卖家、管理端菜单及工作台切换。
- `src/styles/theme.css` 定义颜色、尺寸及通用组件，`shell.css` 统一顶栏、侧栏和抽屉，`mobile.css` 处理窄屏表格和浮层。手机断点与 `src/composables/viewport.ts` 一致。
- `src/api` 负责请求、错误映射和数据类型。修改后端响应结构后在仓库根目录运行 `make -C server tsgen` 更新生成文件。
- `src/views` 按产品区域分组，`src/components` 存放共用组件。`public/favicon.svg` 同时用于站点图标和品牌标识。

## 公开配置

所有 `VITE_*` 参数都会进入浏览器，请勿传入私钥。可在构建时设置 `VITE_ENV_LABEL`、`VITE_DOCS_URL` 以及 `src/config.ts` 列出的经营主体与备案信息。后台站点信息优先于构建默认值。

源码下载入口支持站内绝对路径和公开 HTTPS 链接。开发环境未配置时隐藏，部署修改版请务必按根目录说明提供完整的对应源码。

```sh
VITE_SOURCE_URL=https://example.org/releases/your-version.tar.gz pnpm build
```

登录、注册和找回密码共用 `src/layouts/AuthLayout.vue`。插图由 `src/components/TokenRoutes.vue` 的内联 SVG 绘制，管理端复用插图并隐藏营销文案。无需下载背景图片。
