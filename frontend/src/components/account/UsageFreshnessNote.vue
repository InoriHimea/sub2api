<template>
  <div
    v-if="visible"
    class="flex flex-wrap items-center gap-x-1 gap-y-0.5 text-[10px] leading-tight"
    :class="toneClass"
    :title="hint"
    data-testid="usage-freshness-note"
  >
    <svg
      v-if="refreshing"
      class="h-2.5 w-2.5 shrink-0 animate-spin"
      viewBox="0 0 24 24"
      fill="none"
      aria-hidden="true"
    >
      <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4" />
      <path
        class="opacity-75"
        fill="currentColor"
        d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z"
      />
    </svg>
    <span data-testid="usage-freshness-status">{{ statusLabel }}</span>
    <span v-if="lastSuccessLabel" data-testid="usage-freshness-last-success">{{ lastSuccessLabel }}</span>
    <span v-if="failureLabel" data-testid="usage-freshness-failures">{{ failureLabel }}</span>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { UsageFreshness } from '@/types'
import { formatDateTime } from '@/utils/format'

// QUOTA-01d: surface the backend freshness envelope (QUOTA-01c) for every platform.
//
// Honesty rules carried over from the backend contract:
// - A `fresh` reading renders nothing, so the table stays quiet in the normal case.
// - `stale` means the figures shown are the LAST SUCCESSFUL values retained after a
//   failed probe or an expired cache window, not live quota. The note says so and
//   shows when that success happened; it never implies the numbers are current.
// - `unknown` means no successful reading was ever obtained.
// - `estimated` means the platform has no upstream quota API.
// - `refresh_in_flight` is observational: an explicit refresh is running right now.
// - `failure_count` is what the serving process observed and resets on restart, so
//   it is labelled as consecutive failures rather than as history.
const props = defineProps<{
  freshness?: UsageFreshness | null
}>()

const { t } = useI18n()

const refreshing = computed(() => props.freshness?.refresh_in_flight === true)
const status = computed(() => props.freshness?.status ?? null)

// Only non-fresh states (or an in-flight refresh) earn a note.
const visible = computed(() => {
  if (!props.freshness) return false
  if (refreshing.value) return true
  return status.value === 'stale' || status.value === 'unknown' || status.value === 'estimated'
})

const statusKey = computed(() => {
  if (refreshing.value) return 'admin.accounts.usageFreshness.refreshing'
  switch (status.value) {
    case 'stale':
      return 'admin.accounts.usageFreshness.stale'
    case 'unknown':
      return 'admin.accounts.usageFreshness.unknown'
    case 'estimated':
      return 'admin.accounts.usageFreshness.estimated'
    default:
      return ''
  }
})

const statusLabel = computed(() => (statusKey.value ? t(statusKey.value) : ''))

const hint = computed(() => {
  switch (status.value) {
    case 'stale':
      return t('admin.accounts.usageFreshness.staleHint')
    case 'unknown':
      return t('admin.accounts.usageFreshness.unknownHint')
    case 'estimated':
      return t('admin.accounts.usageFreshness.estimatedHint')
    default:
      return undefined
  }
})

const toneClass = computed(() => {
  if (refreshing.value) return 'text-blue-600 dark:text-blue-400'
  if (status.value === 'stale') return 'text-amber-600 dark:text-amber-400'
  return 'text-gray-500 dark:text-gray-400'
})

// The retained reading's timestamp is only meaningful for a stale note: it tells
// the operator how old the figures actually are.
const lastSuccessLabel = computed(() => {
  if (status.value !== 'stale') return ''
  const at = props.freshness?.last_success_at
  if (!at) return ''
  return t('admin.accounts.usageFreshness.lastSuccess', { time: formatDateTime(at) })
})

const failureLabel = computed(() => {
  if (status.value !== 'stale') return ''
  const count = props.freshness?.failure_count ?? 0
  if (count <= 0) return ''
  return t('admin.accounts.usageFreshness.failureCount', { count })
})
</script>