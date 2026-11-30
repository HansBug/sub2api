import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import accountMessages from '@/i18n/locales/zh/admin/accounts'
import type { AccountListItem } from '@/types'
import type { Channel } from '@/api/admin/channels'
import A6AllocationCell from '../A6AllocationCell.vue'
import { a6SearchFilters } from '@/utils/a6AccountAllocation'

const model = 'public-model'
const revision = '1234567890abcdef'
const marker = { model, version: 1, supplier_id: 104, channel_id: 4605, listing_id: 105 }
const slot = { model, revision, role: 'primary', state: 'selected', domain: '104', share: 0.08000000000000002 }
const account = { id: 73, name: 'A6 S104', group_ids: [2], platform: 'openai', type: 'apikey',
  extra: { a6_pool: marker, a6_dispatch: slot }, quota_limit: 12.5, quota_used: 0.003,
  quota_daily_limit: 2, quota_daily_used: 0, quota_weekly_limit: 6, quota_weekly_used: 1.234 } as unknown as AccountListItem
const member = { ...marker, ...slot }
const commit = { group_id: 2, revision, feasible: true, observed_at: '2030-01-01T00:00:00Z',
  expires_at: '2030-01-02T00:00:00Z', account_ids: [73], members: { '73': member } }
const channel = (change: object = {}) => ({ status: 'active', group_ids: [2],
  features_config: { a6_dispatch: { version: 1, models: { [model]: { ...commit, ...change } } } } }) as Channel
const now = Date.parse('2030-01-01T10:00:00Z')

function cell(row: AccountListItem, value?: Channel, at = now) {
  return mount(A6AllocationCell, { props: { account: row, channel: value, now: at },
    global: { plugins: [createI18n({ legacy: false, locale: 'zh', messages: { zh: { admin: accountMessages } } })] } })
}

describe('A6 allocation in the stock account name cell', () => {
  it('compares the native member with the channel and reads total, daily and weekly USD limits', () => {
    const text = cell(account, channel()).text()
    for (const expected of ['常态首派', '8%', '主用', '渠道已提交', '原生额度', '总', '$0.003', '$12.5', '日', '$2', '周', '$1.234', '$6']) {
      expect(text).toContain(expected)
    }
  })
  it('shows configuration for a mismatching member, old channel or unreadable channel', () => {
    for (const ch of [channel({ revision: 'old' }), channel({ members: {} }), undefined]) {
      const text = cell(account, ch).text()
      expect(text).toContain('配置份额')
      expect(text).toContain('候选版本')
      expect(text).not.toContain('渠道已提交')
    }
  })
  it('distinguishes expiry, standby, a first publication and unlimited native quota', () => {
    expect(cell(account, channel(), Date.parse(commit.expires_at)).text()).toContain('已到期')
    const pending = { ...account, extra: { a6_pool: marker, a6_dispatch: { ...slot, share: 0, role: 'standby',
      state: 'managed_pending', revision: '' } }, quota_limit: null, quota_daily_limit: null, quota_weekly_limit: null }
    expect(cell(pending).text()).toContain('待首次提交')
    expect(cell(pending).text()).toContain('未设上限')
    expect(cell({ ...account, extra: { a6_pool: marker, a6_dispatch: { ...slot, share: 0, role: 'standby' } } }).text()).toContain('备用')
    expect(cell({ ...account, extra: {} }).text()).toBe('')
  })
  it('shows the committed continuity fallback and distinguishes conversation drainage', () => {
    const drain = { ...slot, state: 'draining', role: 'standby', share: 0 }
    const row = { ...account, extra: { a6_pool: marker, a6_dispatch: drain } }
    const ch = channel({ continuity_first: true, continuity_state: 'degraded',
      members: { '73': { ...marker, ...drain } } })
    const text = cell(row, ch, Date.parse(commit.expires_at)).text()
    expect(text).toContain('沿用已提交方案')
    expect(text).toContain('仅续接已有会话')
  })
  it('validates a native name and group when initializing a search link', () => {
    expect(a6SearchFilters('?search=A6%20S104&group=2')).toEqual({ search: 'A6 S104', group: '2' })
    expect(a6SearchFilters('?search=A6%20S104')).toEqual({ search: 'A6 S104', group: '' })
    for (const bad of ['?search=%25', '?search=A6%20S01', '?search=A6%20S104&group=foo', '?search=A6%20S104&search=A6%20S22']) {
      expect(a6SearchFilters(bad)).toBeNull()
    }
  })
  it.each([
    ['openai', 'responses'],
    ['openai', 'chat_completions'],
    ['anthropic', 'messages'],
  ] as const)('shows native committed shares for %s / %s', (platform, protocol) => {
    const row = { ...account, platform, extra: { a6_pool: { ...marker, protocol }, a6_dispatch: slot } }
    const ch = channel({ protocol, enabled: true })
    Object.assign(ch.features_config!.a6_dispatch!, { protocol })
    expect(cell(row, ch).text()).toContain('渠道已提交')
    expect(cell(row, ch).text()).toContain('8%')
  })
  it('shows the closed channel even when accounts retain their previously committed shares', () => {
    const row = { ...account, extra: { a6_pool: { ...marker, protocol: 'responses' }, a6_dispatch: slot } }
    const ch = channel({ protocol: 'responses', enabled: false, feasible: false, revision: 'closed-revision', members: {} })
    Object.assign(ch.features_config!.a6_dispatch!, { protocol: 'responses' })
    const text = cell(row, ch).text()
    expect(text).toContain('已关闭')
    expect(text).toContain('0%')
    expect(text).not.toContain('8%')
  })
  it('keeps the applied share visible while the controller stages the next revision', () => {
    const next = { ...slot, revision: '9876543210abcdef', share: .4 }
    const row = { ...account, extra: { a6_pool: marker, a6_dispatch: next, a6_dispatch_previous: slot } }
    const before = cell(row, channel()).text()
    expect(before).toContain('渠道已提交')
    expect(before).toContain('8%')
    const after = cell(row, channel({ revision: next.revision, members: { '73': { ...marker, ...next } } })).text()
    expect(after).toContain('渠道已提交')
    expect(after).toContain('40%')
  })
  it('does not mark a channel with a different protocol as the applied purchase plan', () => {
    const row = { ...account, extra: { a6_pool: { ...marker, protocol: 'chat_completions' }, a6_dispatch: slot } }
    const ch = channel({ protocol: 'responses', enabled: true })
    Object.assign(ch.features_config!.a6_dispatch!, { protocol: 'responses' })
    expect(cell(row, ch).text()).not.toContain('渠道已提交')
  })
})
