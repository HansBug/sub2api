import type { Channel } from '@/api/admin/channels'
import type { AccountListItem } from '@/types'

function object(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : {}
}

function positive(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0
}

export function isA6Managed(account: AccountListItem): boolean {
  const pool = object(account.extra?.a6_pool)
  return account.platform === 'openai' && account.type === 'apikey' && pool.version === 1
    && typeof pool.model === 'string' && !!pool.model && positive(pool.supplier_id)
    && positive(pool.channel_id) && positive(pool.listing_id)
}

export function a6SearchFilters(query: string) {
  const params = new URLSearchParams(query)
  const names = params.getAll('search'), groups = params.getAll('group')
  const name = names[0] ?? '', group = groups[0] ?? ''
  if (names.length !== 1 || groups.length > 1 || !/^A6 S[1-9]\d*$/.test(name)
    || !positive(Number(name.slice(4)))
    || (groups.length && (!/^[1-9]\d*$/.test(group) || !positive(Number(group))))) return null
  return { search: name, group }
}

export function a6Allocation(account: AccountListItem, channel: Channel | undefined, now: number) {
  if (!isA6Managed(account)) return null
  const pool = object(account.extra?.a6_pool), slot = object(account.extra?.a6_dispatch)
  const share = slot.share, revision = typeof slot.revision === 'string' ? slot.revision : ''
  const configured = slot.model === pool.model && typeof share === 'number' && Number.isFinite(share) && share >= 0 && share <= 1
  const role = slot.state === 'draining' && share === 0 ? 'draining' : slot.state === 'managed_pending' ? 'pending' : slot.state === 'excluded' ? 'excluded'
    : slot.state === 'halted' ? 'halted' : slot.state === 'selected' && slot.role === (share ? 'primary' : 'standby')
      ? (share ? 'primary' : 'standby') : 'unknown'
  const group = account.group_ids?.length === 1 ? account.group_ids[0] : undefined
  const cfg = object(channel?.features_config?.a6_dispatch)
  const marker = object(object(cfg.models)[String(pool.model)])
  const member = object(object(marker.members)[String(account.id)])
  const start = Date.parse(String(marker.observed_at)), end = Date.parse(String(marker.expires_at))
  const matched = configured && !!revision && channel?.status === 'active' && channel.group_ids.length === 1
    && channel.group_ids[0] === group && positive(group) && cfg.version === 1 && marker.group_id === group
    && marker.revision === revision && Array.isArray(marker.account_ids) && marker.account_ids.includes(account.id)
    && ['supplier_id', 'channel_id', 'listing_id'].every(k => member[k] === pool[k])
    && ['role', 'share', 'state', 'domain', 'capacity_per_hour'].every(k => member[k] === slot[k])
    && (marker.feasible === true ? ['primary', 'standby', 'draining', 'excluded'].includes(role)
      : marker.feasible === false && role === 'halted')
    && Number.isFinite(start) && Number.isFinite(end) && start <= now && start < end
  const state = matched ? (now < end ? 'committed' : marker.continuity_first === true && marker.feasible === true ? 'retained' : 'expired') : 'candidate'
  return { share: configured ? share : null, role, revision, state }
}
