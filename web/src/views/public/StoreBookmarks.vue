<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconStar, IconStarFill } from '@arco-design/web-vue/es/icon'
import { Message } from '@arco-design/web-vue'
import { useSessionStore } from '@/stores/session'
import { getSavedStores, setStoreSaved, type SavedStore } from '@/api/console/buy-stores'
import { errMsg } from './Login/helpers'

const props = defineProps<{ sellerRef?: string }>()
const session = useSessionStore()
const router = useRouter()
const route = useRoute()
const opened = ref(false)
const list = shallowRef<SavedStore[]>()
const saving = ref('')
const error = ref('')
const loading = ref(false)
const retry = ref(0)
const saved = computed(() => list.value?.some(row => row.seller_ref === props.sellerRef))
let task: AbortController | undefined

// 账号切换时先丢弃旧列表。店铺页只加载本人收藏，卖家列表等抽屉展开后再读。
watch([() => session.account?.id, () => session.loggedIn, () => props.sellerRef, opened, retry], async (_, __, cleanup) => {
  list.value = undefined
  error.value = saving.value = ''
  loading.value = false
  if (!session.loggedIn || (!props.sellerRef && !opened.value)) return
  const controller = new AbortController()
  task = controller
  const { signal } = controller
  cleanup(() => controller.abort())
  loading.value = true
  try {
    const result = await getSavedStores({ signal, silent: true })
    if (!signal.aborted) list.value = result.items
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '收藏加载失败')
  } finally {
    if (!signal.aborted) loading.value = false
  }
}, { immediate: true })

function open() {
  if (!session.loggedIn) {
    void router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })
  } else if (props.sellerRef) {
    if (error.value) retry.value++
    else void change(props.sellerRef, !saved.value)
  } else opened.value = true
}

async function change(ref: string, save: boolean) {
  if (!task || !list.value || saving.value || !session.loggedIn) return
  const { signal } = task
  saving.value = ref
  try {
    const result = await setStoreSaved(ref, save, { signal, silent: true })
    if (signal.aborted) return
    list.value = result.items
    Message.success(save ? '已收藏，可在卖家列表的「我的收藏」中查看' : '已移除收藏')
  } catch (e) {
    if (!signal.aborted) {
      Message.error(errMsg(e, '未能确认结果，请重试'))
      retry.value++
    }
  } finally {
    if (!signal.aborted) saving.value = ''
  }
}
</script>

<template>
  <a-button :loading="!!sellerRef && (loading || !!saving)" :aria-pressed="sellerRef ? !!saved : undefined" @click="open">
    <template #icon><IconStarFill v-if="saved" class="marked" /><IconStar v-else /></template>
    {{ !sellerRef ? '我的收藏' : error ? '重试收藏状态' : saved ? '已收藏' : '收藏店铺' }}
  </a-button>
  <a-drawer v-if="!sellerRef" :visible="opened && session.loggedIn" title="我的收藏" width="min(480px, 100vw)" :footer="false" unmount-on-close @cancel="opened = false">
    <div v-if="loading" role="status">正在读取收藏…</div>
    <a-result v-else-if="error" status="error" :title="error"><template #extra><a-button @click="retry++">重试</a-button></template></a-result>
    <a-empty v-else-if="!list?.length" description="还没有收藏店铺" />
    <div v-for="item in list" :key="item.seller_ref" class="favorite">
      <router-link v-if="item.visible" :to="{ name: 'seller-storefront', params: { sellerRef: item.seller_ref } }">
        {{ item.display_name }}<small>{{ item.listing_count }} 份在售报价</small>
      </router-link>
      <div v-else>暂无在售报价<small>{{ item.seller_ref }}</small></div>
      <a-button size="small" :loading="saving === item.seller_ref" :disabled="!!saving" @click="change(item.seller_ref, false)">移除</a-button>
    </div>
  </a-drawer>
</template>

<style scoped>
.marked { color: rgb(var(--gold-6)); }
.favorite { display: flex; justify-content: space-between; gap: 12px; align-items: center; padding: 14px 0; border-bottom: 1px solid var(--color-border-2); }
.favorite > :first-child { min-width: 0; overflow-wrap: anywhere; }
.favorite a { color: var(--st-primary-fill); font-weight: 500; }
.favorite small { display: block; margin-top: 4px; font-size: 12px; font-weight: 400; color: var(--st-text-3); }
.favorite .arco-btn { flex-shrink: 0; }
</style>
