/**
 * 错误提示：http.ts 统一在这里弹错误。
 * - 常见错误码带「去处理」按钮（去实名、去充值、添加收款账户等，见 errors.ts ERROR_ACTIONS；推理错误体带 help 时用 help）；
 * - 请求 ID 不再拼在提示文字里，收进「复制错误详情」（提示、错误码、状态、请求 ID、时间）；
 * - 409 conflict（状态已被改过）：写操作遇到时自动重载当前页，提示「已刷新为最新状态」，不用自己刷新。
 *   只对「单子已被别人处理 / 状态已变」这类过期状态重载（STALE_RE，或后端没给中文原因）；
 *   「该主体已在其他账号完成实名」「收款账户未通过验证」这类业务规则拦截也用 409，但重载会丢掉正在填的表单，照常提示不重载。
 * 管理端接口不给去处理按钮（那些入口是买家 / 卖家页面）。
 */
import { h } from 'vue'
import { Message } from '@arco-design/web-vue'
import { ApiError, errorAction, errorDetailText, isStaleConflict } from './errors'
import { refreshPage } from '@/utils/page-refresh'
import { copyToClipboard } from '@/utils/clipboard'

let navigate: ((to: string) => void) | null = null

/** main.ts 注入路由跳转（避免 api 层直接依赖 router 造成循环引用）。 */
export function setErrorNavigator(fn: (to: string) => void) {
  navigate = fn
}

const linkStyle = 'margin-left:10px;color:rgb(var(--primary-6));cursor:pointer;white-space:nowrap;font-size:13px'

export function showApiError(err: ApiError, ctx: { admin: boolean; method: string }) {
  // 409：别人刚改过 / 别的标签页处理过。写操作自动重载当前页（GET 不重载，避免循环）
  if (isStaleConflict(err) && ctx.method !== 'GET') {
    refreshPage()
    Message.warning({ content: `${err.message}；已刷新为最新状态`, duration: 4000 })
    return
  }
  const act = ctx.admin ? undefined : errorAction(err)
  let close: (() => void) | undefined
  const inst = Message.error({
    duration: act ? 8000 : 5000,
    closable: true,
    content: () =>
      h('span', [
        err.message,
        act
          ? h(
              'a',
              {
                style: linkStyle,
                onClick: () => {
                  close?.()
                  navigate?.(act.to)
                },
              },
              act.label,
            )
          : null,
        err.requestId || err.status >= 500
          ? h(
              'a',
              {
                style: linkStyle + ';color:var(--color-text-3)',
                onClick: () => {
                  void copyToClipboard(errorDetailText(err)).then((ok) => (ok ? Message.success('错误详情已复制，可发给客服') : Message.info(errorDetailText(err))))
                },
              },
              '复制错误详情',
            )
          : null,
      ]),
  })
  close = () => inst.close()
}
