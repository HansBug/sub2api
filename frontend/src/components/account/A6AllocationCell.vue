<template>
  <div v-if="allocation" class="mt-1 space-y-0.5 text-xs leading-4 tabular-nums text-gray-600 dark:text-gray-300" data-testid="a6-allocation">
    <div class="flex flex-wrap items-baseline gap-x-1.5">
      <span>{{ t(base + ((allocation.state === 'committed' || allocation.state === 'retained') ? 'nominal' : 'configured')) }}</span>
      <strong class="font-semibold text-gray-900 dark:text-gray-100">{{ shareText }}</strong>
      <span>{{ t(base + allocation.role) }}</span>
    </div>
    <div v-if="allocation.revision" class="text-gray-500 dark:text-gray-400" :title="allocation.revision">
      {{ t(base + allocation.state) }} · <span class="font-mono">{{ allocation.revision }}</span>
    </div>
    <div>
      {{ t(base + 'quota') }}
      <template v-if="limits.length">
        <span v-for="limit in limits" :key="limit.key" class="ml-1 inline-block whitespace-nowrap">
          {{ t(base + limit.key) }} {{ money(limit.used) }} / {{ money(limit.limit) }}
        </span>
      </template>
      <span v-else>{{ t(base + 'unlimited') }}</span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { Channel } from '@/api/admin/channels'
import type { AccountListItem } from '@/types'
import { a6Allocation } from '@/utils/a6AccountAllocation'

const props = defineProps<{ account: AccountListItem; channel?: Channel; now: number }>()
const { t, locale } = useI18n()
const base = 'admin.accounts.a6Allocation.'
const allocation = computed(() => a6Allocation(props.account, props.channel, props.now))
const shareText = computed(() => {
  const share = allocation.value?.share
  if (share == null) return '—'
  if (share > 0 && share < 0.00005) return '<0.01%'
  return Intl.NumberFormat(locale.value, { style: 'percent', maximumFractionDigits: 2 }).format(share)
})
const currency = computed(() => Intl.NumberFormat(locale.value, {
  style: 'currency', currency: 'USD', currencyDisplay: 'narrowSymbol', minimumFractionDigits: 0, maximumFractionDigits: 6
}))
const money = (value?: number | null) => typeof value === 'number' && Number.isFinite(value) ? currency.value.format(value) : '—'
const limits = computed(() => {
  const a = props.account
  return [
    { key: 'total', used: a.quota_used, limit: a.quota_limit },
    { key: 'daily', used: a.quota_daily_used, limit: a.quota_daily_limit },
    { key: 'weekly', used: a.quota_weekly_used, limit: a.quota_weekly_limit }
  ].filter(v => typeof v.limit === 'number' && v.limit > 0)
})
</script>
