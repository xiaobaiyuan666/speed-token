/**
 * 路由切换进度：路由守卫开始时记下目标路径，导航完成（含页面代码下载完）或失败时清空。
 * components/NavProgress.vue 据此在页面顶部画 2px 进度条（延迟 150ms 才出现，快的切换不闪）。
 */
import { computed, ref } from 'vue'

/** 正在进入的目标路径；null = 没有进行中的跳转 */
export const pendingPath = ref<string | null>(null)
export const navigating = computed(() => pendingPath.value !== null)

/** 本次跳转链的起点路径：守卫重定向后 to.redirectedFrom 指向它，用来认出同一条链的收尾 */
let pendingOrigin: string | null = null

/** origin = to.redirectedFrom?.path（守卫重定向后的再次进入），没有时起点就是 path 本身 */
export function startNav(path: string, origin?: string) {
  pendingPath.value = path
  pendingOrigin = origin ?? path
}

/**
 * 传 path 时只在它仍属于当前这次跳转时清空：被新导航取代的旧导航结束（afterEach 带 cancelled）不应提前收起进度条。
 * origin 用来认重定向：守卫重定向到的目标正好是当前页时，vue-router 判为 NAVIGATION_DUPLICATED，
 * 不再跑 beforeEach，afterEach 拿到的是重定向目标、redirectedFrom 是链的起点。
 */
export function endNav(path?: string, origin?: string) {
  if (path !== undefined && pendingPath.value !== path && (origin === undefined || pendingOrigin !== origin)) return
  pendingPath.value = null
  pendingOrigin = null
}
