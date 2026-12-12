// 恢复上架前连通检测的提示与轮询。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { pollResumeTask, resumeOutcomeText, type ResumeTaskLike } from '../src/utils/resume-probe.ts'

test('resumeOutcomeText：连通失败给出原因', () => {
  const r = resumeOutcomeText({ resumed: [], skipped: [{ listing_id: 'lst_1', reason: 'x' }], reason: '连通检测未通过：鉴权失败' })
  assert.equal(r.ok, false)
  assert.equal(r.text, '连通检测未通过：鉴权失败')
})

test('resumeOutcomeText：通过并恢复，没恢复的去重列出原因', () => {
  const r = resumeOutcomeText({
    resumed: ['lst_1'],
    skipped: [
      { listing_id: 'lst_2', reason: '该挂牌被运营暂停，需运营解除' },
      { listing_id: 'lst_3', reason: '该挂牌被运营暂停，需运营解除' },
    ],
  })
  assert.equal(r.ok, true)
  assert.match(r.text, /已恢复 1 个挂牌/)
  assert.match(r.text, /2 个没恢复：该挂牌被运营暂停，需运营解除$/)
})

test('resumeOutcomeText：通过但一个都没恢复、没有结果', () => {
  assert.equal(resumeOutcomeText({ resumed: [], skipped: [{ listing_id: 'a', reason: '挂牌已在售' }] }).ok, false)
  assert.equal(resumeOutcomeText(null).ok, false)
})

test('pollResumeTask：完成即返回，超时与离开返回 null', async () => {
  const seq: ResumeTaskLike[] = [
    { status: 'pending', outcome: null },
    { status: 'running', outcome: null },
    { status: 'done', outcome: { resumed: ['x'], skipped: [] } },
  ]
  let i = 0
  const sleep = async () => {}
  const got = await pollResumeTask(async () => seq[Math.min(i++, seq.length - 1)], { sleep })
  assert.equal(got?.status, 'done')
  assert.equal(i, 3)

  const never = await pollResumeTask(async () => ({ status: 'pending', outcome: null }), { sleep, tries: 3 })
  assert.equal(never, null)

  let calls = 0
  const left = await pollResumeTask(
    async () => {
      calls++
      return { status: 'pending', outcome: null }
    },
    { sleep, alive: () => calls < 2 },
  )
  assert.equal(left, null)
  assert.equal(calls, 2)
})
