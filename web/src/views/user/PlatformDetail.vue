<script setup lang="ts">
/**
 * 上游平台详情：
 * - 平台卡片：名称、地址、类型、出站代理、分组数、挂牌数、近 24 小时成交与成功率、服务费率；
 * - 余额卡（BalanceCard）、成本同步设置（SyncSettings；改汇率或加价后弹 RepriceModal 批量改价）；
 * - 分组表（GroupTable）：点开进资产详情「成本与同步」页签；「成本变动记录」抽屉（CostHistoryTable）；「更多」里按分组暂停、恢复、撤回审核、下架；
 * - 有未通过验真或审核的挂牌时，平台卡片上方提示一行（计数 rejected_n，原因与报告在资产详情；修改并重新提交后提示消失）；
 * - 平台级操作：新增分组（复用导入第二、三步）、待提交的分组、整体暂停 / 整体恢复、修改地址或代理（BaseChangeModal）、删除平台。
 * 成本、倍率、利润只给卖家本人看。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  deletePlatform,
  getPlatform,
  pausePlatform,
  resumePlatform,
  type PatchPlatformResp,
  type PlatformDetailResp,
  type PlatformGroup,
  type PlatformOpResp,
  type RepriceRow,
} from '@/api/console/sell-platforms'
import { getEligibility } from '@/api/console/sell-onboarding'
import { isApiError } from '@/api/errors'
import { formatNumber, formatPpm, formatTime } from '@/utils/format'
import { proxyText } from '@/utils/proxy'
import { errText } from './AssetDetail/sell-utils'
import { PLATFORM_TYPE_TEXT } from './PlatformImport/import-utils'
import { PLATFORM_STATUS } from './PlatformDetail/platform-utils'
import BalanceCard from './PlatformDetail/BalanceCard.vue'
import SyncSettings from './PlatformDetail/SyncSettings.vue'
import GroupTable from './PlatformDetail/GroupTable.vue'
import CostHistoryTable from './PlatformDetail/CostHistoryTable.vue'
import RepriceModal from './PlatformDetail/RepriceModal.vue'
import BaseChangeModal from './PlatformDetail/BaseChangeModal.vue'

const route = useRoute()
const router = useRouter()
const id = computed(() => String(route.params.id))

const data = ref<PlatformDetailResp | null>(null)
const loading = ref(true)
const notFound = ref(false)
const loadErr = ref('')
const frozen = ref(false)
const p = computed(() => data.value?.platform ?? null)

async function load() {
  loadErr.value = ''
  try {
    data.value = await getPlatform(id.value, { silent: true })
    notFound.value = false
  } catch (e) {
    if (isApiError(e) && e.status === 404) notFound.value = true
    else loadErr.value = errText(e)
  } finally {
    loading.value = false
  }
}
watch(id, () => {
  loading.value = true
  load()
}, { immediate: true })
getEligibility()
  .then((e) => (frozen.value = !!e.frozen))
  .catch(() => undefined)

/* ---------------- 成本同步设置 → 批量改价 ---------------- */
const reprice = reactive({ visible: false, rows: [] as RepriceRow[], fee: 0 })
function onSaved(r: PatchPlatformResp) {
  if (data.value) data.value.platform = r.platform
  if (r.reprice_preview && r.reprice_preview.length) {
    reprice.rows = r.reprice_preview
    reprice.fee = r.fee_rate_ppm
    reprice.visible = true
  }
}

/* ---------------- 成本变动记录抽屉 ---------------- */
const history = reactive({ visible: false, group: null as PlatformGroup | null })
const openHistory = (g: PlatformGroup) => Object.assign(history, { visible: true, group: g })

/* ---------------- 平台级操作 ---------------- */
const baseVisible = ref(false)
const busy = ref(false)

function opSummary(r: PlatformOpResp, verb: string) {
  const bad = r.groups.filter((g) => !g.ok)
  if (!bad.length) Message.success(`已${verb}全部 ${r.groups.length} 个分组`)
  else {
    const why = bad.map((g) => (typeof g.error === 'string' ? g.error : g.error?.message)).filter(Boolean)[0]
    Message.warning(`${r.groups.length - bad.length} 个分组已${verb}，${bad.length} 个未${verb}${why ? `（${why}）` : ''}`)
  }
}

function confirmPause() {
  Modal.confirm({
    title: '整体暂停该平台的全部挂牌？',
    content: '平台下全部分组的在售挂牌暂停接单（买家看到「卖家暂停」），验真中的挂牌不受影响。可随时整体恢复。',
    okText: '整体暂停',
    onBeforeOk: async () => {
      try {
        const r = await pausePlatform(id.value, { silent: true })
        opSummary(r, '暂停')
        await load()
        return true
      } catch (e) {
        Message.error(errText(e))
        return false
      }
    },
  })
}
async function doResume() {
  busy.value = true
  try {
    const r = await resumePlatform(id.value, { silent: true })
    opSummary(r, '恢复')
    await load()
  } catch (e) {
    Message.error(errText(e))
  } finally {
    busy.value = false
  }
}
function confirmDelete() {
  Modal.confirm({
    title: '删除该上游平台？',
    content: '只有平台下没有验真中、待审、在售或暂停的挂牌时才能删除。删除后平台设置不可恢复，已下架的挂牌与历史记录保留。',
    okText: '删除',
    okButtonProps: { status: 'danger' },
    onBeforeOk: async () => {
      try {
        await deletePlatform(id.value, { silent: true })
        Message.success('平台已删除')
        router.push('/sell/platforms')
        return true
      } catch (e) {
        Message.error(errText(e))
        return false
      }
    },
  })
}
function onMore(v: unknown) {
  if (v === 'base') baseVisible.value = true
  else if (v === 'pending') router.push({ path: '/sell/platforms/import', query: { platform: id.value, step: '3' } })
  else if (v === 'delete') confirmDelete()
}
</script>

<template>
  <div class="st-page">
    <PageHeader :title="p?.name ?? '上游平台详情'" :breadcrumb="['卖家中心', '上游平台', p?.name ?? '平台详情']">
      <template v-if="p" #extra>
        <a-button v-if="p.status === 'paused'" :loading="busy" :disabled="frozen" @click="doResume">整体恢复</a-button>
        <a-button v-else :disabled="frozen || !p.listed_n" @click="confirmPause">整体暂停</a-button>
        <a-dropdown trigger="click" @select="onMore">
          <a-button>更多<icon-down /></a-button>
          <template #content>
            <a-doption value="base" :disabled="frozen">修改地址或代理</a-doption>
            <a-doption value="pending">待提交的分组</a-doption>
            <a-doption value="delete" :disabled="frozen">删除平台</a-doption>
          </template>
        </a-dropdown>
        <a-button type="primary" :disabled="frozen" @click="router.push({ path: '/sell/platforms/import', query: { platform: p.id } })"><template #icon><icon-plus /></template>新增分组</a-button>
      </template>
    </PageHeader>

    <a-spin :loading="loading" class="pd__spin">
      <EmptyState v-if="notFound" title="平台不存在" description="平台可能已删除，或不属于当前账号。">
        <a-button @click="router.push('/sell/platforms')">返回上游平台</a-button>
      </EmptyState>
      <a-alert v-else-if="loadErr" type="error">{{ loadErr }} <a-link @click="load">重试</a-link></a-alert>
      <template v-else-if="data && p">
        <a-alert v-if="frozen" type="warning" class="pd__mb">卖出能力已冻结，暂时只能查看。</a-alert>
        <a-alert v-if="p.rejected_n" type="warning" class="pd__mb">有 {{ p.rejected_n }} 个挂牌未通过验真或审核。分组表「挂牌」列标有「未通过」的分组，点击可进入资产详情查看原因与报告；修改并重新提交后此提示即消失。</a-alert>
        <div class="pd__top">
          <div class="st-card pd__card">
            <div class="pd__card-head">
              <span class="pd__name">{{ p.name }}</span>
              <a-tag size="small" :color="PLATFORM_STATUS[p.status]?.color">{{ PLATFORM_STATUS[p.status]?.label ?? p.status }}</a-tag>
            </div>
            <a-descriptions :column="{ xs: 1, md: 2 }" size="small" :label-style="{ width: '110px', color: 'var(--st-text-3)' }">
              <a-descriptions-item label="接口地址"><span class="st-num">{{ p.base_url }}</span></a-descriptions-item>
              <a-descriptions-item label="平台类型">{{ PLATFORM_TYPE_TEXT[p.platform_type] ?? p.platform_type }}</a-descriptions-item>
              <a-descriptions-item label="出站代理"><span :class="{ 'st-num': !!p.proxy }">{{ proxyText(p.proxy) }}</span></a-descriptions-item>
              <a-descriptions-item label="充值汇率"><span class="st-num">{{ p.recharge_fx }}</span> 元 / 美元</a-descriptions-item>
              <a-descriptions-item label="加价比例"><span class="st-num">{{ p.markup_percent }}%</span></a-descriptions-item>
              <a-descriptions-item label="服务费率"><span class="st-num">{{ formatPpm(p.fee_rate_ppm) }}</span></a-descriptions-item>
              <a-descriptions-item label="分组"><span class="st-num">{{ p.groups_n }}</span></a-descriptions-item>
              <a-descriptions-item label="挂牌">
                在售 <span class="st-num">{{ p.listed_n }}</span> · 验真中 <span class="st-num">{{ p.verifying_n }}</span> · 暂停 <span class="st-num">{{ p.paused_n }}</span>
              </a-descriptions-item>
              <a-descriptions-item label="近 24 小时成交"><span class="st-num">{{ formatNumber(data.summary.orders_24h) }}</span> 笔</a-descriptions-item>
              <a-descriptions-item label="近 24 小时成功率"><span class="st-num">{{ formatPpm(data.summary.success_rate_24h_ppm) }}</span></a-descriptions-item>
              <a-descriptions-item label="读取能力">
                <!-- 还没有分组 Key 时测不了，原来显示成「不可用」 -->
                <template v-if="!p.groups_n">添加分组后检测</template>
                <template v-else-if="p.sync_caps">倍率接口{{ p.sync_caps.billing ? '可用' : '不可用' }} · 用量接口{{ p.sync_caps.usage ? '可用' : '不可用' }}</template>
                <template v-else>尚未检测</template>
                <span v-if="p.caps_checked_at" class="pd__muted">（{{ formatTime(p.caps_checked_at, 'MM-DD HH:mm') }}）</span>
              </a-descriptions-item>
              <a-descriptions-item label="导入时间">{{ formatTime(p.created_at, 'YYYY-MM-DD HH:mm') }}</a-descriptions-item>
            </a-descriptions>
          </div>
          <BalanceCard :balance="data.balance" :platform="p" :groups="data.groups" class="pd__balance" />
        </div>

        <div class="st-card pd__groups">
          <div class="pd__section-title">
            分组 <span class="pd__muted">每个分组是一个资产，点分组名进入资产详情。生效倍率 = 分组倍率 × 峰时倍率；成本、倍率与利润只有你能看到。</span>
          </div>
          <GroupTable :groups="data.groups" :frozen="frozen" @history="openHistory" @changed="load" />
        </div>

        <SyncSettings :platform="p" :groups="data.groups" :disabled="frozen" @saved="onSaved" />
      </template>
    </a-spin>

    <a-drawer v-model:visible="history.visible" :width="720" :footer="false" unmount-on-close :title="history.group ? `成本变动记录 · ${history.group.group_name}` : '成本变动记录'">
      <CostHistoryTable v-if="history.group" :asset-id="history.group.asset_id" />
    </a-drawer>
    <RepriceModal v-if="p" v-model:visible="reprice.visible" :platform-id="p.id" :rows="reprice.rows" :fee-rate-ppm="reprice.fee" @done="load" />
    <BaseChangeModal v-if="p" v-model:visible="baseVisible" :platform="p" @done="load" />
  </div>
</template>

<style scoped>
.pd__spin { display: block; width: 100%; }
.pd__mb { margin-bottom: 12px; }
.pd__top { display: grid; grid-template-columns: minmax(0, 2fr) minmax(260px, 1fr); gap: 16px; margin-bottom: 16px; }
@media (max-width: 960px) { .pd__top { grid-template-columns: 1fr; } }
.pd__card { padding: 16px 20px; }
.pd__card-head { display: flex; align-items: center; gap: 8px; margin-bottom: 10px; }
.pd__name { font-size: 16px; font-weight: 600; }
.pd__groups { padding: 16px 20px; margin-bottom: 16px; }
.pd__section-title { font-weight: 600; margin-bottom: 10px; }
.pd__section-title .pd__muted { font-weight: normal; margin-left: 8px; }
.pd__muted { color: var(--st-text-3); font-size: 12px; }
</style>
