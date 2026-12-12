<script setup lang="ts">
/**
 * 挂牌有进行中的认定程序时的顶部提示「该挂牌有进行中的认定程序，申诉截止 ×月×日」+「查看并申诉」。
 * 我的挂牌（不传 listingIds，显示全部进行中的）与资产详情（传该资产下的挂牌 ID，只显示这些挂牌的）共用。
 * 数据：GET /api/console/sell/cases?active=1（草稿卖家看不到，接口已排除）；失败不提示、不显示。
 */
import { computed, onMounted, ref } from 'vue'
import { listSellerCases, type CaseListItem } from '@/api/console/cases'
import { listingCaseBanner } from '@/utils/cases'

const props = defineProps<{ listingIds?: string[] }>()
const items = ref<CaseListItem[]>([])

onMounted(async () => {
  try {
    items.value = (await listSellerCases({ active: 1, page_size: 50 }, { silent: true })).items ?? []
  } catch {
    items.value = []
  }
})

const shown = computed(() => (props.listingIds ? items.value.filter((c) => props.listingIds!.includes(c.listing.id)) : items.value))
</script>

<template>
  <a-alert v-for="c in shown" :key="c.id" :type="c.appeal_open && !c.appealed ? 'warning' : 'info'" :show-icon="true">
    {{ listingCaseBanner(c) }}
    <template #action>
      <router-link :to="{ path: '/sell/cases', query: { id: c.id } }">
        <a-button size="mini" :type="c.appeal_open && !c.appealed ? 'primary' : 'secondary'">{{ c.appeal_open && !c.appealed ? '查看并申诉' : c.appeal_open ? '查看或修改申诉' : '查看' }}</a-button>
      </router-link>
    </template>
  </a-alert>
</template>
