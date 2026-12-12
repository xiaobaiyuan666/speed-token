<script setup lang="ts">
/**
 * 平台托管账号的交接页（/auth/handoff#<交接码>）：管理端「托管账号 › 进入卖家中心」打开这里，
 * 用一次性交接码换成该账号的会话后进入卖家中心「上游平台」。交接码放在地址的 # 后面，不会发给服务器日志或第三方。
 */
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { http } from '@/api/http'
import { useSessionStore } from '@/stores/session'

const router = useRouter()
const session = useSessionStore()
const error = ref('')

onMounted(async () => {
  const token = location.hash.replace(/^#/, '')
  history.replaceState(null, '', location.pathname) // 立即从地址栏去掉交接码
  if (!/^[0-9a-f]{64}$/.test(token)) {
    error.value = '交接码无效，请回到管理端重新进入'
    return
  }
  try {
    await http.post('/auth/handoff', { token }, { silent: true })
    await session.load()
    router.replace('/sell/platforms')
  } catch {
    error.value = '交接码无效或已过期，请回到管理端重新进入'
  }
})
</script>

<template>
  <div class="ho">
    <a-result v-if="error" status="warning" :title="error" />
    <a-spin v-else tip="正在进入卖家中心…" />
  </div>
</template>

<style scoped>
.ho { min-height: 60vh; display: flex; align-items: center; justify-content: center; }
</style>
