import { onMounted, onUnmounted, ref } from 'vue'

/** 不轮询案件，切回标签页时立即更新期限。最终资格仍由服务端在提交时判定。 */
export function useDisputeClock() {
  const now = ref(Date.now())
  const tick = () => { now.value = Date.now() }
  let timer: ReturnType<typeof setInterval>
  onMounted(() => {
    timer = setInterval(tick, 10_000)
    document.addEventListener('visibilitychange', tick)
  })
  onUnmounted(() => {
    clearInterval(timer)
    document.removeEventListener('visibilitychange', tick)
  })
  return now
}
