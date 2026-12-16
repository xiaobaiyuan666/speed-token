<script setup lang="ts">
/**
 * 上游平台：卖家导入的上游中转平台列表。一个平台下每个分组是一个资产，分组下每个模型是一个挂牌。
 * 点击「导入上游平台」进入向导；点击行进入平台详情。成本、倍率只给卖家本人看。
 */
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Term from '@/components/Term.vue'
import { listPlatforms, type PlatformDTO } from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { errText } from './AssetDetail/sell-utils'
import { PLATFORM_TYPE_TEXT } from './PlatformImport/import-utils'
import { PLATFORM_STATUS, SYNC_MODE_TEXT } from './PlatformDetail/platform-utils'

const router = useRouter()
const items = ref<PlatformDTO[]>([])
const loading = ref(true)
const loadError = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    items.value = (await listPlatforms({ silent: true })).items ?? []
  } catch (e) {
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)

const open = (p: PlatformDTO) => router.push(`/sell/platforms/${p.id}`)
</script>

<template>
  <div class="st-page">
    <PageHeader title="上游平台">
      <!-- 四层名词一处讲清，悬停看解释 -->
      <template #description>
        从上游中转平台一次导入多个分组，按成本与加价比例给出建议售价。层级：<Term k="上游平台" /> → <Term k="分组" />（导入后即一个<Term k="资产" />）→ <Term k="挂牌" />（分组里的每个模型）。
      </template>
      <template #extra>
        <a-link @click="router.push('/sell/listings')">我的挂牌</a-link>
        <a-button type="primary" @click="router.push('/sell/platforms/import')"><template #icon><icon-plus /></template>导入上游平台</a-button>
      </template>
    </PageHeader>

    <a-alert v-if="loadError" type="error" class="pl__mb">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>

    <div class="st-card">
      <a-spin :loading="loading" class="pl__spin">
        <EmptyState v-if="!loading && !items.length && !loadError" title="还没有导入上游平台" description="填写平台地址、充值汇率与加价比例，再添加分组 Key，即可一次上架多个模型。">
          <a-button type="primary" @click="router.push('/sell/platforms/import')">导入上游平台</a-button>
        </EmptyState>
        <a-table v-else row-key="id" :data="items" :pagination="false" :scroll="{ x: 960 }" :row-class="() => 'pl__row'" @row-click="(r: any) => open(r as PlatformDTO)">
          <template #columns>
            <a-table-column :width="180">
              <template #title><Term k="上游平台">平台名称</Term></template>
              <template #cell="{ record: p }">
                <div class="pl__name">{{ p.name }}</div>
                <div class="pl__muted st-num">{{ p.base_host }}</div>
              </template>
            </a-table-column>
            <a-table-column title="平台类型" :width="130"><template #cell="{ record: p }">{{ PLATFORM_TYPE_TEXT[p.platform_type] ?? p.platform_type }}</template></a-table-column>
            <a-table-column title="状态" :width="110">
              <template #cell="{ record: p }"><a-tag size="small" :color="PLATFORM_STATUS[p.status as keyof typeof PLATFORM_STATUS]?.color ?? 'gray'">{{ PLATFORM_STATUS[p.status as keyof typeof PLATFORM_STATUS]?.label ?? p.status }}</a-tag></template>
            </a-table-column>
            <a-table-column :width="80" align="right"><template #title><Term k="分组" /></template><template #cell="{ record: p }"><span class="st-num">{{ p.groups_n }}</span></template></a-table-column>
            <a-table-column title="在售 / 验真中 / 暂停" :width="160" align="right">
              <template #cell="{ record: p }"><span class="st-num">{{ p.listed_n }} / {{ p.verifying_n }} / {{ p.paused_n }}</span></template>
            </a-table-column>
            <a-table-column title="成本同步" :width="110">
              <template #cell="{ record: p }">
                {{ SYNC_MODE_TEXT[p.sync_mode as keyof typeof SYNC_MODE_TEXT] ?? p.sync_mode }}
                <a-tooltip v-if="p.sync_mode !== 'off' && !p.sync_enabled" content="平台已临时停用成本同步，恢复后自动继续">
                  <icon-exclamation-circle class="pl__warn" />
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="加价比例" :width="100" align="right"><template #cell="{ record: p }"><span class="st-num">{{ p.markup_percent }}%</span></template></a-table-column>
            <a-table-column title="导入时间" :width="150"><template #cell="{ record: p }">{{ formatTime(p.created_at, 'YYYY-MM-DD HH:mm') }}</template></a-table-column>
            <a-table-column title="操作" :width="90" fixed="right">
              <template #cell="{ record: p }"><a-link @click.stop="open(p)">查看详情</a-link></template>
            </a-table-column>
          </template>
        </a-table>
      </a-spin>
    </div>
  </div>
</template>

<style scoped>
.pl__mb { margin-bottom: 12px; }
.pl__spin { display: block; width: 100%; }
.pl__name { font-weight: 500; }
.pl__muted { color: var(--st-text-3); font-size: 12px; }
.pl__warn { color: var(--st-warning); margin-left: 4px; }
:deep(.pl__row) { cursor: pointer; }
</style>
