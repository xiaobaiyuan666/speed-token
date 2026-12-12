/**
 * 文档全部页面：slug → 页面。导航顺序见 ../docs-core.ts 的 DOC_NAV（单测核对两边一致）。
 */
import type { DocPage } from '../docs-core'
import { START_PAGES } from './start'
import { API_PAGES } from './api'
import { RULE_PAGES } from './rules'
import { CLIENT_PAGES } from './clients'

export const ALL_PAGES: DocPage[] = [...START_PAGES, ...API_PAGES, ...RULE_PAGES, ...CLIENT_PAGES]

export const PAGE_MAP: Record<string, DocPage> = Object.fromEntries(ALL_PAGES.map((p) => [p.slug, p]))
