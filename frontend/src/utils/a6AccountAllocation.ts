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
  const protocol = pool.protocol ?? 'responses'
  const supported = protocol === 'messages'
    ? account.platform === 'anthropic'
    : account.platform === 'openai' && (protocol === 'responses' || protocol === 'chat_completions')
  return supported && account.type === 'apikey' && pool.version === 1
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

function slotAllocation(slot: Record<string, unknown>, model: unknown) {
  const share = slot.share
  const valid = slot.model === model && typeof share === 'number' && Number.isFinite(share) && share >= 0 && share <= 1
  let role = 'unknown'
  if (slot.state === 'selected' && slot.role === (share ? 'primary' : 'standby')) role = share ? 'primary' : 'standby'
  if (slot.state === 'draining' && share === 0) role = 'draining'
  if (slot.state === 'managed_pending') role = 'pending'
  if (slot.state === 'excluded' || slot.state === 'halted') role = slot.state
  return { share: valid ? share : null, role, revision: typeof slot.revision === 'string' ? slot.revision : '' }
}

export function a6Allocation(account: AccountListItem, channel: Channel | undefined, now: number) {
  if (!isA6Managed(account)) return null
  const pool = object(account.extra?.a6_pool)
  const staged = object(account.extra?.a6_dispatch)
  const candidate = { ...slotAllocation(staged, pool.model), state: 'candidate' }
  const cfg = object(channel?.features_config?.a6_dispatch)
  const marker = object(object(cfg.models)[String(pool.model)])
  const group = account.group_ids?.length === 1 ? account.group_ids[0] : undefined
  if (!positive(group) || channel?.status !== 'active' || channel.group_ids.length !== 1
    || channel.group_ids[0] !== group || cfg.version !== 1 || marker.group_id !== group) return candidate

  const protocol = pool.protocol ?? 'responses'
  const legacy = protocol === 'responses' && cfg.protocol === undefined
    && marker.protocol === undefined && marker.enabled === undefined
  if (!legacy && (cfg.protocol !== protocol || marker.protocol !== protocol)) return candidate
  if (marker.enabled === false && marker.feasible === false && typeof marker.revision === 'string') {
    return { share: 0, role: 'halted', revision: marker.revision, state: 'closed' }
  }
  if ((!legacy && marker.enabled !== true) || !Array.isArray(marker.account_ids) || !marker.account_ids.includes(account.id)) return candidate
  const start = Date.parse(String(marker.observed_at)), end = Date.parse(String(marker.expires_at))
  if (!Number.isFinite(start) || !Number.isFinite(end) || start > now || start >= end) return candidate
  const member = object(object(marker.members)[String(account.id)])
  if (!['supplier_id', 'channel_id', 'listing_id'].every(k => member[k] === pool[k])) return candidate

  for (const slot of [staged, object(account.extra?.a6_dispatch_previous)]) {
    const current = slotAllocation(slot, pool.model)
    if (!current.revision || current.revision !== marker.revision || current.share === null) continue
    if (!['role', 'share', 'state', 'domain', 'capacity_per_hour'].every(k => member[k] === slot[k])) continue
    const validRole = marker.feasible === true ? ['primary', 'standby', 'draining', 'excluded'].includes(current.role)
      : marker.feasible === false && current.role === 'halted'
    if (validRole) {
      const state = now < end ? 'committed' : marker.continuity_first === true && marker.feasible === true ? 'retained' : 'expired'
      return { ...current, state }
    }
  }
  return candidate
}
