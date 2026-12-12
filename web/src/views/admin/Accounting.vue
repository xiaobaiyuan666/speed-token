<script setup lang="ts">
/**
 * 会计分录：财务、超管。
 * 凭证由系统每天凌晨从现有台账（钱包、卖家科目、结算明细、采购预付 / 追偿台账、坏账、采购专票）自动生成，一天一类业务一张；
 * 本页只读查询、导出给金蝶 / 用友、看试算平衡表、看每日核对（第 14 项不变式），可重新生成一段日期、改科目代码与名称。
 * 页签：本月状态 / 凭证 / 试算平衡表 / 生成与核对 / 科目设置（地址栏 ?tab= 记住）。
 * 首页「本月状态」看生成到哪天、是否平衡、不平项；上月凭证核对平衡后系统备好导出包（凭证 + 试算平衡表），
 * 默认上月、记住上次的格式一键下载；「重新生成」收进「生成与核对」的更多操作，已导出的月份重新生成前先确认。
 */
import { computed, h, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import AutoTag from '@/components/AutoTag.vue'
import {
  acctExportURL,
  acctMonthPackageURL,
  checkAcct,
  checkAcctExport,
  getAcctMonthStatus,
  getAcctStatus,
  getTrialBalance,
  listAcctDays,
  listAcctSubjects,
  listAcctVouchers,
  rebuildAcct,
  trialBalanceCSVURL,
  updateAcctSubject,
  type AcctCheck,
  type AcctDay,
  type AcctStatus,
  type AcctSubject,
  type AcctFormat,
  type AcctVoucher,
  type MonthStatus,
  type TrialBalance,
} from '@/api/admin/accounting'
import { formatTime } from '@/utils/format'
import { errMsg, toastErr } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import { useAutoQuery } from '@/composables/auto-query'

type Tab = 'status' | 'vouchers' | 'trial' | 'days' | 'subjects'
const TABS: Tab[] = ['status', 'vouchers', 'trial', 'days', 'subjects']
const route = useRoute()
const router = useRouter()
const tab = ref<Tab>(TABS.includes(route.query.tab as Tab) ? (route.query.tab as Tab) : 'status')
function onTab() {
  router.replace({ query: { ...route.query, tab: tab.value } })
  loadTab()
}

const status = ref<AcctStatus | null>(null)
const subjects = ref<AcctSubject[]>([])
async function loadStatus() {
  try {
    status.value = await getAcctStatus({ silent: true })
  } catch (e) {
    toastErr(e)
  }
}
async function loadSubjects() {
  try {
    subjects.value = (await listAcctSubjects({ silent: true })).items ?? []
  } catch (e) {
    toastErr(e)
  }
}
const subjectOpts = computed(() => subjects.value.map((x) => ({ value: x.role, label: `${x.code} ${x.name}` })))
const bizOpts = computed(() => (status.value?.biz_types ?? []).map((x) => ({ value: x.code, label: x.label })))
const CATEGORY: Record<string, string> = { asset: '资产', liability: '负债', equity: '权益', cost: '成本', pnl: '损益' }

// ---- 本月状态与月度导出包 ----
const ms = ref<MonthStatus | null>(null)
const msLoading = ref(false)
const pkgFmt = ref<AcctFormat>('generic')
const FMT_LABEL: Record<AcctFormat, string> = { generic: '通用', kingdee: '金蝶', yonyou: '用友' }
async function loadMonth() {
  msLoading.value = true
  try {
    ms.value = await getAcctMonthStatus({ silent: true })
    pkgFmt.value = ms.value.package?.format ?? ms.value.default_format
    fmt.value = ms.value.default_format
  } catch (e) {
    toastErr(e)
  } finally {
    msLoading.value = false
  }
}
function downloadPackage(month: string, f: AcctFormat) {
  window.open(acctMonthPackageURL(month, f), '_blank')
  // 下载即记「已导出」：稍后刷新状态
  setTimeout(() => void loadMonth(), 2000)
}

// ---- 凭证 ----
const today = dayjs().format('YYYY-MM-DD')
const vf = reactive({ range: [dayjs().startOf('month').format('YYYY-MM-DD'), today] as string[], biz: '', subject: '' })
const subjectTotal = ref<{ debit_micros: number; credit_micros: number } | null>(null)
const vouchers = usePaged<AcctVoucher>(async (pq) => {
  const r = await listAcctVouchers({ ...pq, from: vf.range[0], to: vf.range[1], biz_type: vf.biz || undefined, subject: vf.subject || undefined })
  subjectTotal.value = r.subject_total ?? null
  return r
})
const expanded = ref<string[]>([])
const fmt = ref<'generic' | 'kingdee' | 'yonyou'>('generic')
const exporting = ref(false)
/** 多行提示（Modal 的字符串内容不换行） */
const lines = (text: string) => () => h('div', { style: 'white-space: pre-line' }, text)
/** 先预检（跨度、登录、跳过的日子都在本页提示），再打开下载链接；条件与列表一致（含科目） */
async function doExport() {
  const [from, to] = vf.range
  if (!from || !to) {
    Message.warning('请先选期间')
    return
  }
  if (dayjs(to).diff(dayjs(from), 'day') + 1 > 366) {
    Message.warning('一次最多导出 366 天，请缩短期间')
    return
  }
  const q = { from, to, biz_type: vf.biz || undefined, subject: vf.subject || undefined }
  exporting.value = true
  try {
    const c = await checkAcctExport(q, { silent: true })
    const go = () => window.open(acctExportURL({ ...q, format: fmt.value }), '_blank')
    if (!c.skipped.length) {
      if (!c.vouchers) Message.warning('这段时间没有可导出的凭证')
      else go()
      return
    }
    const list = c.skipped.slice(0, 8).map((x) => `${x.day}：${x.reason}`)
    if (c.skipped.length > 8) list.push(`……共 ${c.skipped.length} 天`)
    if (!c.vouchers) {
      Modal.warning({ title: '没有可导出的凭证', content: lines(`所选期间含未定稿凭证，暂不能导出：\n${list.join('\n')}`) })
      return
    }
    Modal.confirm({
      title: `${c.skipped.length} 天凭证未定稿，已跳过`,
      content: lines(`仅导出已定稿的 ${c.vouchers} 张凭证。跳过的日期：\n${list.join('\n')}\n未定稿凭证通常于次日凌晨自动定稿。`),
      okText: '导出其余凭证',
      onOk: go,
    })
  } catch (e) {
    toastErr(e)
  } finally {
    exporting.value = false
  }
}

// ---- 试算平衡表 ----
const month = ref(dayjs().format('YYYY-MM'))
const tb = ref<TrialBalance | null>(null)
const tbLoading = ref(false)
async function loadTrial() {
  tbLoading.value = true
  try {
    tb.value = await getTrialBalance(month.value, { silent: true })
  } catch (e) {
    toastErr(e)
  } finally {
    tbLoading.value = false
  }
}

/** 先取一次数据（出错在本页提示）；这个月还没全部按全天生成时先确认 */
async function exportTrial() {
  try {
    const t = await getTrialBalance(month.value, { silent: true })
    tb.value = t
    const go = () => window.open(trialBalanceCSVURL(month.value), '_blank')
    if (t.complete) return go()
    Modal.confirm({
      title: '本月存在未定稿凭证',
      content: '表中数字可能变动（导出文件末尾会注明），建议月结后再导出。',
      okText: '仍然导出',
      onOk: go,
    })
  } catch (e) {
    toastErr(e)
  }
}

// ---- 生成与核对 ----
const days = ref<AcctDay[]>([])
const daysLoading = ref(false)
async function loadDays() {
  daysLoading.value = true
  try {
    days.value = (await listAcctDays({ from: dayjs().subtract(60, 'day').format('YYYY-MM-DD'), to: today }, { silent: true })).items ?? []
  } catch (e) {
    toastErr(e)
  } finally {
    daysLoading.value = false
  }
}
const check = computed<AcctCheck | null>(() => status.value?.last_check ?? null)
const rb = reactive({ range: [dayjs().subtract(1, 'day').format('YYYY-MM-DD'), today] as string[], saving: false, err: '' })
async function doRebuild(confirmExported = false) {
  rb.err = ''
  const [from, to] = rb.range
  if (!from || !to) {
    rb.err = '请选日期'
    return
  }
  if (dayjs(to).diff(dayjs(from), 'day') + 1 > (status.value?.max_rebuild_days ?? 92)) {
    rb.err = `一次最多 ${status.value?.max_rebuild_days ?? 92} 天`
    return
  }
  rb.saving = true
  try {
    const r = await rebuildAcct({ from, to, confirm_exported: confirmExported || undefined }, { silent: true })
    Message.success(`已重新生成 ${r.days.length} 天${r.check ? (r.check.ok ? '，核对通过' : '，核对不平，请看下方明细') : ''}`)
    await Promise.all([loadStatus(), loadDays()])
  } catch (e) {
    const msg = errMsg(e)
    if (!confirmExported && msg.includes('已经导出过')) {
      // 已导出的月份重新生成前先确认，生成后该月标「导出后有改动，须整月重导」
      Modal.confirm({
        title: '这段日期里有已导出的月份',
        content: msg.replace(/。确认要重新生成.*$/, '。'),
        okText: '仍然重新生成',
        onOk: () => doRebuild(true),
      })
      return
    }
    rb.err = msg
  } finally {
    rb.saving = false
  }
}
const checking = ref(false)
async function doCheck() {
  checking.value = true
  try {
    const r = await checkAcct({ silent: true })
    Message[r.ok ? 'success' : 'warning'](r.ok ? '核对通过' : '核对不平，请看明细')
    await Promise.all([loadStatus(), loadDays()])
  } catch (e) {
    toastErr(e)
  } finally {
    checking.value = false
  }
}

// ---- 科目设置 ----
const se = reactive({ visible: false, role: '', code: '', name: '', err: '', saving: false })
function openSubject(x: AcctSubject) {
  Object.assign(se, { visible: true, role: x.role, code: x.code, name: x.name, err: '', saving: false })
}
async function saveSubject() {
  se.err = ''
  if (!/^[0-9A-Za-z][0-9A-Za-z.-]{0,31}$/.test(se.code.trim())) se.err = '科目代码 1～32 位，只能用数字、字母、点和横线'
  else if (!se.name.trim() || [...se.name.trim()].length > 60) se.err = '科目名称 1～60 字'
  if (se.err) return false
  se.saving = true
  try {
    await updateAcctSubject(se.role, { code: se.code.trim(), name: se.name.trim() }, { silent: true })
    Message.success('已保存')
    void loadSubjects()
    return true
  } catch (e) {
    se.err = errMsg(e)
    return false
  } finally {
    se.saving = false
  }
}

function loadTab() {
  if (tab.value === 'status') void loadMonth()
  else if (tab.value === 'vouchers') vouchers.reload()
  else if (tab.value === 'trial') void loadTrial()
  else if (tab.value === 'days') void loadDays()
}
onMounted(async () => {
  await Promise.all([loadStatus(), loadSubjects()])
  loadTab()
  if (tab.value !== 'status') void loadMonth() // 记住的导出格式
})
const t = (v: string | null | undefined) => formatTime(v, 'YYYY-MM-DD HH:mm')
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const vouchersQuery = useAutoQuery({ instant: () => [vf.range, vf.biz, vf.subject], run: () => vouchers.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="系统每天从业务台账自动生成会计凭证，供查询、导出与试算平衡。" help="每日自动生成记账凭证，支持导出至金蝶、用友。" />
    <a-alert v-if="check && !check.ok" type="error">
      截止 {{ check.day }} 的每日核对不一致（{{ check.items.filter((x) => !x.ok).map((x) => x.name).join('；') }}）。请在「生成与核对」中查看明细，必要时重新生成相关日期。
    </a-alert>
    <a-alert v-else-if="check" type="success">截止 {{ check.day }}（{{ t(check.cutoff) }}）核对通过：凭证借贷平衡，往来科目余额与业务台账一致。</a-alert>
    <div class="st-card">
      <div class="ac-bar">
        <a-radio-group v-model="tab" type="button" @change="onTab">
          <a-radio value="status">本月状态</a-radio>
          <a-radio value="vouchers">凭证</a-radio>
          <a-radio value="trial">试算平衡表</a-radio>
          <a-radio value="days">生成与核对</a-radio>
          <a-radio value="subjects">科目设置</a-radio>
        </a-radio-group>
        <span class="ac-sub">最近生成到 {{ status?.last_day ?? '—' }} · 最早有台账 {{ status?.first_day ?? '—' }}</span>
      </div>

      <!-- 本月状态与月度导出包 -->
      <template v-if="tab === 'status'">
        <a-spin :loading="msLoading" style="display: block">
          <div v-if="ms" class="ac-box">
            <div class="ac-title">本月（{{ ms.month }}）</div>
            <div>
              已按全天生成到 <b>{{ ms.generated_to ?? '—' }}</b>
              <template v-if="ms.partial_day">，{{ ms.partial_day }} 当天未结束（只生成到当时，结束后系统按全天重算）</template>
            </div>
            <div v-if="ms.missing_days.length" class="ac-warn ac-gap">未生成日期：{{ ms.missing_days.join('、') }}</div>
            <div class="ac-gap">
              <template v-if="ms.last_check">
                <a-tag :class="['st-tag', ms.last_check.ok ? 'st-tag--green' : 'st-tag--red']">{{ ms.last_check.ok ? '核对平衡' : '核对不平' }}</a-tag>
                截止 {{ ms.last_check.day }}
                <template v-if="!ms.last_check.ok">
                  ：{{ ms.last_check.items.filter((x) => !x.ok).map((x) => x.name).join('；') }}。到「生成与核对」看明细。
                </template>
              </template>
              <span v-else class="ac-sub">还没有核对记录</span>
            </div>
          </div>
          <div v-if="ms" class="ac-box">
            <div class="ac-title">上月（{{ ms.last_month }}）导出包</div>
            <template v-if="ms.package">
              <div>
                {{ ms.package.vouchers }} 张凭证，借贷合计 <Money :value="ms.package.debit_micros" :tooltip="false" />，试算平衡
                <AutoTag rule="accounting.month_package" label="上月凭证核对平衡后自动备好导出包" />
                <span class="ac-sub ac-ml">备好于 {{ t(ms.package.ready_at) }}</span>
              </div>
              <div class="ac-gap">
                <a-tag v-if="ms.package.stale_at" class="st-tag st-tag--red">导出后有改动，须整月重导</a-tag>
                <a-tag v-else-if="ms.package.exported_at" class="st-tag st-tag--green">已导出（{{ t(ms.package.exported_at) }}，{{ FMT_LABEL[ms.package.exported_format ?? 'generic'] }}）</a-tag>
                <a-tag v-else class="st-tag st-tag--orange">待下载</a-tag>
                <span v-if="ms.package.stale_days.length" class="ac-sub ac-ml">导出后重新生成过：{{ ms.package.stale_days.join('、') }}</span>
              </div>
              <a-space>
                <a-select v-model="pkgFmt" style="width: 130px">
                  <a-option value="generic">通用列头</a-option>
                  <a-option value="kingdee">金蝶列头</a-option>
                  <a-option value="yonyou">用友列头</a-option>
                </a-select>
                <a-button type="primary" :disabled="!!ms.package_block" @click="downloadPackage(ms.package.month, pkgFmt)">{{ ms.package.exported_at ? '重新下载' : '下载上月导出包' }}</a-button>
              </a-space>
              <div v-if="ms.package_block" class="ac-gap"><a-tag class="st-tag st-tag--red">暂不能下载</a-tag><span class="ac-sub ac-ml">{{ ms.package_block }}</span></div>
              <div class="ac-sub ac-gap">导出包含凭证与试算平衡表（CSV）。</div>
            </template>
            <div v-else class="ac-sub">{{ ms.package_note }}</div>
          </div>
          <a-table v-if="ms && ms.recent.length" :data="ms.recent" row-key="month" :pagination="false" size="small" :scroll="{ x: 760 }">
            <template #columns>
              <a-table-column title="月份" data-index="month" :width="100" />
              <a-table-column title="凭证" :width="80"><template #cell="{ record }">{{ record.vouchers }} 张</template></a-table-column>
              <a-table-column title="借贷合计" align="right" :width="150"><template #cell="{ record }"><Money :value="record.debit_micros" /></template></a-table-column>
              <a-table-column title="状态" :width="220">
                <template #cell="{ record }">
                  <a-tag v-if="record.stale_at" class="st-tag st-tag--red" size="small">须整月重导</a-tag>
                  <a-tag v-else-if="record.exported_at" class="st-tag st-tag--green" size="small">已导出 {{ t(record.exported_at) }}</a-tag>
                  <a-tag v-else class="st-tag st-tag--orange" size="small">待下载</a-tag>
                </template>
              </a-table-column>
              <a-table-column title="" :width="100"><template #cell="{ record }"><a-link @click="downloadPackage(record.month, pkgFmt)">下载</a-link></template></a-table-column>
            </template>
          </a-table>
        </a-spin>
      </template>

      <!-- 凭证 -->
      <template v-else-if="tab === 'vouchers'">
        <a-form :model="vf" layout="inline" class="ac-filter" @submit="vouchersQuery.flush()" @keydown.enter="vouchersQuery.flush()">
          <a-form-item label="期间"><a-range-picker v-model="vf.range" value-format="YYYY-MM-DD" style="width: 260px" /></a-form-item>
          <a-form-item label="业务类型"><a-select v-model="vf.biz" :options="bizOpts" allow-clear placeholder="全部" style="width: 160px" /></a-form-item>
          <a-form-item label="科目"><a-select v-model="vf.subject" :options="subjectOpts" allow-clear allow-search placeholder="全部" style="width: 240px" /></a-form-item>
          <a-form-item>
            <a-space>
              <a-select v-model="fmt" style="width: 130px">
                <a-option value="generic">通用列头</a-option>
                <a-option value="kingdee">金蝶列头</a-option>
                <a-option value="yonyou">用友列头</a-option>
              </a-select>
              <a-button :loading="exporting" @click="doExport">导出 CSV</a-button>
            </a-space>
          </a-form-item>
        </a-form>
        <div v-if="subjectTotal" class="ac-sub ac-gap">
          所选科目在期间内：借方 <Money :value="subjectTotal.debit_micros" :tooltip="false" />，贷方 <Money :value="subjectTotal.credit_micros" :tooltip="false" />
        </div>
        <a-table size="small"
          v-model:expanded-keys="expanded"
          row-key="id"
          :data="vouchers.items.value"
          :loading="vouchers.loading.value"
          :pagination="vouchers.pager"
          :scroll="{ x: 900 }"
          :expandable="{ width: 40 }"
          @page-change="vouchers.onPageChange"
          @page-size-change="vouchers.onPageSizeChange"
        >
          <template #empty>
            <div class="ac-empty">
              <template v-if="vouchers.error.value">加载失败，<a-link @click="vouchers.load()">重试</a-link></template>
              <template v-else>所选期间暂无凭证</template>
            </div>
          </template>
          <template #expand-row="{ record }">
            <a-table :data="record.lines" row-key="line_no" :pagination="false" size="small" :bordered="false">
              <template #columns>
                <a-table-column title="#" data-index="line_no" :width="50" />
                <a-table-column title="摘要" data-index="memo" />
                <a-table-column title="科目" :width="260"><template #cell="{ record: l }"><span class="st-num">{{ l.subject_code }}</span> {{ l.subject_name }}</template></a-table-column>
                <a-table-column title="借方" align="right" :width="140"><template #cell="{ record: l }"><Money v-if="l.debit_micros" :value="l.debit_micros" /></template></a-table-column>
                <a-table-column title="贷方" align="right" :width="140"><template #cell="{ record: l }"><Money v-if="l.credit_micros" :value="l.credit_micros" /></template></a-table-column>
              </template>
            </a-table>
          </template>
          <template #columns>
            <a-table-column title="凭证号" :width="120"><template #cell="{ record }"><span class="st-num">{{ record.voucher_no }}</span><div class="ac-sub">{{ record.period }}</div></template></a-table-column>
            <a-table-column title="日期" :width="130">
              <template #cell="{ record }">{{ record.day }}<a-tag v-if="record.partial" size="small" class="st-tag st-tag--orange ac-ml">当天未结束</a-tag></template>
            </a-table-column>
            <a-table-column title="业务类型" data-index="biz_label" :width="150" />
            <a-table-column title="分录" :width="80"><template #cell="{ record }">{{ record.lines.length }} 行</template></a-table-column>
            <a-table-column title="借方合计" align="right" :width="150"><template #cell="{ record }"><Money :value="record.debit_micros" /></template></a-table-column>
            <a-table-column title="贷方合计" align="right" :width="150"><template #cell="{ record }"><Money :value="record.credit_micros" /></template></a-table-column>
            <a-table-column title="台账行数" data-index="source_rows" :width="100" />
          </template>
        </a-table>
        <div class="ac-sub ac-gap">
          凭证号按月连续编号，金额精确到分。
        </div>
      </template>

      <!-- 试算平衡表 -->
      <template v-else-if="tab === 'trial'">
        <a-space class="ac-filter">
          <a-month-picker v-model="month" value-format="YYYY-MM" @change="loadTrial" />
          <a-button @click="loadTrial">刷新</a-button>
          <a-button @click="exportTrial">导出 CSV</a-button>
          <template v-if="tb">
            <a-tag :class="['st-tag', tb.balanced ? 'st-tag--green' : 'st-tag--red']">{{ tb.balanced ? '借贷平衡' : '借贷不平' }}</a-tag>
            <a-tag v-if="!tb.complete" class="st-tag st-tag--orange">本月存在未定稿凭证</a-tag>
          </template>
        </a-space>
        <a-table size="small" :data="tb?.rows ?? []" row-key="role" :loading="tbLoading" :pagination="false" :scroll="{ x: 1100 }">
          <template #columns>
            <a-table-column title="科目" :width="260"><template #cell="{ record }"><span class="st-num">{{ record.subject_code }}</span> {{ record.subject_name }}</template></a-table-column>
            <a-table-column title="期初借方" align="right"><template #cell="{ record }"><Money v-if="record.opening_debit_micros" :value="record.opening_debit_micros" /></template></a-table-column>
            <a-table-column title="期初贷方" align="right"><template #cell="{ record }"><Money v-if="record.opening_credit_micros" :value="record.opening_credit_micros" /></template></a-table-column>
            <a-table-column title="本期借方" align="right"><template #cell="{ record }"><Money v-if="record.debit_micros" :value="record.debit_micros" /></template></a-table-column>
            <a-table-column title="本期贷方" align="right"><template #cell="{ record }"><Money v-if="record.credit_micros" :value="record.credit_micros" /></template></a-table-column>
            <a-table-column title="期末借方" align="right"><template #cell="{ record }"><Money v-if="record.closing_debit_micros" :value="record.closing_debit_micros" /></template></a-table-column>
            <a-table-column title="期末贷方" align="right"><template #cell="{ record }"><Money v-if="record.closing_credit_micros" :value="record.closing_credit_micros" /></template></a-table-column>
          </template>
        </a-table>
        <div v-if="tb" class="ac-total">
          合计：期初 <Money :value="tb.total.opening_debit_micros" /> / <Money :value="tb.total.opening_credit_micros" /> ·
          本期 <Money :value="tb.total.debit_micros" /> / <Money :value="tb.total.credit_micros" /> ·
          期末 <Money :value="tb.total.closing_debit_micros" /> / <Money :value="tb.total.closing_credit_micros" />（借 / 贷）
        </div>
      </template>

      <!-- 生成与核对 -->
      <template v-else-if="tab === 'days'">
        <a-collapse :bordered="false" class="ac-gap">
          <a-collapse-item key="more" header="重新生成与核对">
            <div class="ac-sub ac-gap">
              台账补录、科目映射调整或核对不一致排查后可重新生成，单次最多 {{ status?.max_rebuild_days ?? 92 }} 天；已导出月份重新生成后需整月重新导出。
            </div>
            <a-space>
              <a-range-picker v-model="rb.range" value-format="YYYY-MM-DD" style="width: 260px" />
              <a-button :loading="rb.saving" @click="doRebuild()">重新生成</a-button>
              <a-button :loading="checking" @click="doCheck">立即核对</a-button>
            </a-space>
            <div v-if="rb.err" class="ac-warn ac-gap">{{ rb.err }}</div>
          </a-collapse-item>
        </a-collapse>
        <div v-if="check" class="ac-box">
          <div class="ac-title">每日核对：截止 {{ check.day }} {{ t(check.cutoff) }}，{{ check.ok ? '全部通过' : '存在不一致项' }} · 核对于 {{ t(check.checked_at) }}</div>
          <a-table :data="check.items" row-key="key" :pagination="false" size="small" :scroll="{ x: 980 }">
            <template #columns>
              <a-table-column title="核对项" data-index="name" :width="320" />
              <a-table-column title="台账" align="right" :width="160"><template #cell="{ record }"><Money :value="record.ledger_micros" detail /></template></a-table-column>
              <a-table-column title="分录" align="right" :width="160"><template #cell="{ record }"><Money :value="record.gl_micros" detail /></template></a-table-column>
              <a-table-column title="差额" align="right" :width="140"><template #cell="{ record }"><Money v-if="record.diff_micros" :value="record.diff_micros" detail /></template></a-table-column>
              <a-table-column title="结果" :width="200">
                <template #cell="{ record }">
                  <a-tag :class="['st-tag', record.ok ? 'st-tag--green' : 'st-tag--red']">{{ record.ok ? '一致' : '不平' }}</a-tag>
                  <span v-if="record.note && !record.ok" class="ac-sub">{{ record.note }}</span>
                </template>
              </a-table-column>
            </template>
          </a-table>
          <div v-if="check.gaps.length" class="ac-warn ac-gap">未生成日期：{{ check.gaps.join('、') }}</div>
        </div>
        <a-table size="small" :data="days" row-key="day" :loading="daysLoading" :pagination="{ pageSize: 31 }" :scroll="{ x: 900 }">
          <template #columns>
            <a-table-column title="日期" :width="150">
              <template #cell="{ record }">{{ record.day }}<a-tag v-if="record.partial" size="small" class="st-tag st-tag--orange ac-ml">当天未结束</a-tag></template>
            </a-table-column>
            <a-table-column title="凭证 / 分录" :width="120"><template #cell="{ record }">{{ record.vouchers }} / {{ record.lines }}</template></a-table-column>
            <a-table-column title="借贷合计" align="right" :width="150"><template #cell="{ record }"><Money :value="record.debit_micros" /></template></a-table-column>
            <a-table-column title="台账行数" data-index="source_rows" :width="100" />
            <a-table-column title="生成" :width="200"><template #cell="{ record }">{{ t(record.generated_at) }}<div class="ac-sub">{{ record.generated_by ? '财务手工' : '系统任务' }}</div></template></a-table-column>
            <a-table-column title="核对" :width="120">
              <template #cell="{ record }">
                <a-tag v-if="record.check_ok !== null" :class="['st-tag', record.check_ok ? 'st-tag--green' : 'st-tag--red']">{{ record.check_ok ? '一致' : '不平' }}</a-tag>
                <span v-else class="ac-sub">—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>

      <!-- 科目设置 -->
      <template v-else>
        <a-alert class="ac-gap">科目代码、名称可按财务软件设置修改，导入前请先在财务软件中建立对应科目。</a-alert>
        <a-table size="small" :data="subjects" row-key="role" :pagination="false" :scroll="{ x: 1000 }">
          <template #columns>
            <a-table-column title="代码" data-index="code" :width="120" />
            <a-table-column title="名称" data-index="name" :width="260" />
            <a-table-column title="类别" :width="80"><template #cell="{ record }">{{ CATEGORY[record.category] }}</template></a-table-column>
            <a-table-column title="余额方向" :width="90"><template #cell="{ record }">{{ record.direction === 'debit' ? '借' : '贷' }}</template></a-table-column>
            <a-table-column title="对应的业务台账" data-index="note" />
            <a-table-column title="" :width="80" fixed="right"><template #cell="{ record }"><a-link @click="openSubject(record)">修改</a-link></template></a-table-column>
          </template>
        </a-table>
      </template>
    </div>

    <a-modal :mask-closable="false" v-model:visible="se.visible" title="修改科目" :ok-loading="se.saving" :on-before-ok="saveSubject" unmount-on-close>
      <a-form layout="vertical" :model="se">
        <a-form-item label="科目代码" required><a-input v-model="se.code" :max-length="32" /></a-form-item>
        <a-form-item label="科目名称" required><a-input v-model="se.name" :max-length="60" /></a-form-item>
      </a-form>
      <div v-if="se.err" class="ac-warn">{{ se.err }}</div>
    </a-modal>
  </div>
</template>

<style scoped>
.ac-bar { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 12px; }
.ac-filter { margin-bottom: 12px; }
.ac-sub { font-size: 12px; color: var(--st-text-3); }
.ac-warn { font-size: 12px; color: var(--st-danger); }
.ac-gap { margin: 8px 0; }
.ac-ml { margin-left: 6px; }
.ac-empty { padding: 24px; color: var(--st-text-3); text-align: center; }
.ac-box { border: 1px solid var(--st-border); border-radius: 6px; padding: 12px 16px; margin-bottom: 12px; }
.ac-title { font-weight: 600; margin-bottom: 6px; }
.ac-total { margin-top: 10px; font-size: 13px; }
</style>
