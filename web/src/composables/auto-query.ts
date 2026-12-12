/**
 * 筛选自动查询：
 * - 下拉、日期、勾选、用户选择器等改动即查（instant）；
 * - 文本框按回车立即查，或停止输入 400ms 后查（text）；
 * - 筛选栏不再放「查询」按钮，只留「重置」。
 *
 *   const listQuery = useAutoQuery({
 *     instant: () => [filters.status, filters.range],
 *     text: () => [filters.keyword],
 *     run: () => list.reload(),
 *   })
 *   <a-form :model="filters" layout="inline" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
 *
 * 去重：只有筛选值和上次查询时不同才查；回车（flush）时有待查的文本立即查。
 *
 * 触发来源（run 的参数）：instant 下拉等改动、debounce 停止输入 400ms、flush 回车、blur 失焦、manual 外部直接调。
 * 输入格式校验：防抖触发时输入可能还没打完，run 里遇到格式不合法应不报错、不发请求，并返回 false；
 * 只在 flush / blur 时显示格式错误。run 返回 false 表示本次没查，不记为「已查过」，之后回车或失焦还会再查。
 *   <a-input v-model="filters.keyword" @blur="listQuery.blur()" />
 */
import { getCurrentInstance, onBeforeUnmount, watch } from 'vue'

/** 文本框停止输入多久后查询（毫秒） */
export const AUTO_QUERY_DELAY = 400

export type AutoQuerySource = 'instant' | 'debounce' | 'flush' | 'blur' | 'manual'

/** 只在回车或失焦时显示输入格式错误；防抖、下拉改动触发时不报错 */
export const showsFormatError = (src: AutoQuerySource) => src === 'flush' || src === 'blur' || src === 'manual'

export function useAutoQuery(o: { instant?: () => unknown; text?: () => unknown; run: (source: AutoQuerySource) => unknown; delay?: number }) {
  const delay = o.delay ?? AUTO_QUERY_DELAY
  let timer: ReturnType<typeof setTimeout> | null = null
  const snap = () => JSON.stringify([o.instant?.() ?? null, o.text?.() ?? null])
  let last = snap()

  function clear() {
    if (timer) clearTimeout(timer)
    timer = null
  }
  /** 立即查询（记下本次筛选值；run 返回 false 表示格式不合法没查，不记） */
  function run(source: AutoQuerySource = 'manual') {
    clear()
    const prev = last
    last = snap()
    const r = o.run(source)
    if (r === false) last = prev
  }
  /** 筛选值与上次查询不同才查 */
  function maybe(source: AutoQuerySource) {
    clear()
    if (snap() !== last) run(source)
  }
  /** 回车：有待查的改动立即查 */
  function flush() {
    if (timer || snap() !== last) run('flush')
  }
  /** 文本框失焦：同回车 */
  function blur() {
    if (timer || snap() !== last) run('blur')
  }
  /** 外部已经按当前筛选加载过（比如重置后自己调了 reload）：记下当前值，不再重复查 */
  function sync() {
    clear()
    last = snap()
  }

  if (o.instant) watch(o.instant, () => maybe('instant'), { deep: true })
  if (o.text)
    watch(
      o.text,
      () => {
        clear()
        timer = setTimeout(() => maybe('debounce'), delay)
      },
      { deep: true },
    )
  if (getCurrentInstance()) onBeforeUnmount(clear)
  return { run, flush, blur, sync }
}
