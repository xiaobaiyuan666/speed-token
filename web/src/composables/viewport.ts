/**
 * 窄屏判断：宽度小于 768px 按手机布局——侧栏改抽屉、工作台切换收进头像菜单、余额只显示金额。
 * 全站共用一个 matchMedia 监听；样式层的同一断点在 styles/mobile.css（两处的 767px 要一起改）。
 */
import { readonly, ref } from 'vue'

export const MOBILE_QUERY = '(max-width: 767px)'

const mobile = ref(false)
let bound = false

function bind() {
  if (bound || typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
  bound = true
  const mq = window.matchMedia(MOBILE_QUERY)
  mobile.value = mq.matches
  mq.addEventListener('change', (e) => (mobile.value = e.matches))
}

/** 当前是否手机宽度（< 768px），响应式 */
export function useIsMobile() {
  bind()
  return readonly(mobile)
}
