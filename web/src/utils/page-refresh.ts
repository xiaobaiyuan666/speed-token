/**
 * 页面整页重载：接口回 409 conflict（状态已被别人或别的标签页改过）时，http.ts 调 refreshPage()，
 * UserLayout、AdminLayout 的 <router-view> 用 pageRefreshKey 做 key，当前页重新挂载、重新拉数据，并提示「已刷新为最新状态」。
 */
import { ref } from 'vue'

export const pageRefreshKey = ref(0)

export function refreshPage() {
  pageRefreshKey.value++
}
