/**
 * 手写接口类型与后端生成类型（api/generated/，server/cmd/tsgen 生成）的编译期一致性检查。
 *
 * 规则（Conforms<手写, 生成>）：
 * - 手写类型的每个字段都必须是后端真有的字段（后端改名、删字段后，手写里的旧字段会报错，不再在页面上悄悄显示「—」）；
 * - 共有字段的手写类型必须能赋给后端类型（手写可以更窄，如把 string 收窄成状态码联合；不能比后端宽，
 *   如后端不会给 null 却写了 | null、后端是必有字段却写成可选）；
 * - 手写可以少写后端字段（页面用不到的不用写）。
 * 后端是 unknown（json.RawMessage 等）或 Record<string, unknown> 的字段不检查。
 *
 * 用法（在 api 文件末尾）：
 *   export type KycContractChecks = [Expect<Conforms<AdminKycItem, G.AdminKycItem>>, …]
 * 不一致时 vue-tsc 报「Type '{ stale: …; mismatch: … }' does not satisfy the constraint 'true'」，stale / mismatch 里是出问题的字段名。
 */

type Loose = Record<string, unknown>

/** 手写有、后端没有的字段 */
export type StaleKeys<H, G> = Exclude<keyof H, keyof G>

/** 字段里嵌套的对象：手写可以少写（各层字段变可选），类型照样比对；嵌套的已登记类型另行逐个检查 */
type Nested<T> = T extends readonly (infer U)[]
  ? Nested<U>[]
  : T extends (...args: never[]) => unknown
    ? T
    : T extends object
      ? { [P in keyof T]?: Nested<T[P]> }
      : T

/** 共有字段中无法赋给后端类型的字段名。 */
export type MismatchKeys<H, G> = Extract<keyof H, keyof G> extends infer K
  ? K extends keyof H & keyof G
    ? [H[K]] extends [Nested<G[K]>]
      ? never
      : [Loose] extends [G[K]]
        ? never
        : K
    : never
  : never

// infer 让报错信息直接列出字段名（不显示成 MismatchKeys<…>）
export type Conforms<H, G> =
  StaleKeys<H, G> extends infer S
    ? MismatchKeys<H, G> extends infer M
      ? [S | M] extends [never]
        ? true
        : { stale: S; mismatch: M }
      : never
    : never

/** 联合类型（状态码）：手写的每个取值后端都有 */
export type ConformsUnion<H, G> = [H] extends [G] ? true : { stale: Exclude<H, G> }

export type Expect<T extends true> = T
