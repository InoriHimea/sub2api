import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import UsageFreshnessNote from '../UsageFreshnessNote.vue'
import type { UsageFreshness } from '@/types'
import type * as VueI18n from 'vue-i18n'

// QUOTA-01d: the note must convey retained/stale figures honestly, stay quiet for
// a fresh reading, and surface an in-flight explicit refresh.

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof VueI18n>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, named?: Record<string, unknown>) =>
        named
          ? `${key}(${Object.entries(named)
              .map(([k, v]) => `${k}=${String(v)}`)
              .join(',')})`
          : key
    })
  }
})

vi.mock('@/utils/format', () => ({
  formatDateTime: (value: string) => `FORMATTED:${value}`
}))

function mountNote(freshness?: UsageFreshness | null) {
  return mount(UsageFreshnessNote, { props: { freshness } })
}

const STALE: UsageFreshness = {
  status: 'stale',
  source: 'upstream_api',
  last_success_at: '2026-12-05T10:00:00Z',
  last_attempt_at: '2026-12-05T12:00:00Z',
  failure_count: 3,
  last_error: 'usage API error: 503'
}

describe('UsageFreshnessNote', () => {
  it('renders nothing without an envelope', () => {
    expect(mountNote(undefined).find('[data-testid="usage-freshness-note"]').exists()).toBe(false)
    expect(mountNote(null).find('[data-testid="usage-freshness-note"]').exists()).toBe(false)
  })

  it('stays quiet for a fresh reading so the table is not noisy', () => {
    const wrapper = mountNote({ status: 'fresh', source: 'upstream_api', age_seconds: 12 })
    expect(wrapper.find('[data-testid="usage-freshness-note"]').exists()).toBe(false)
  })

  it('marks retained figures stale and shows when the last success happened', () => {
    const wrapper = mountNote(STALE)
    const note = wrapper.find('[data-testid="usage-freshness-note"]')
    expect(note.exists()).toBe(true)
    expect(wrapper.find('[data-testid="usage-freshness-status"]').text()).toBe(
      'admin.accounts.usageFreshness.stale'
    )
    expect(wrapper.find('[data-testid="usage-freshness-last-success"]').text()).toBe(
      'admin.accounts.usageFreshness.lastSuccess(time=FORMATTED:2026-12-05T10:00:00Z)'
    )
    expect(wrapper.find('[data-testid="usage-freshness-failures"]').text()).toBe(
      'admin.accounts.usageFreshness.failureCount(count=3)'
    )
    expect(note.classes()).toContain('text-amber-600')
    // The hint must say these are retained values, not live quota.
    expect(note.attributes('title')).toBe('admin.accounts.usageFreshness.staleHint')
  })

  it('never renders the raw upstream error text', () => {
    const wrapper = mountNote(STALE)
    expect(wrapper.html()).not.toContain('usage API error: 503')
  })

  it('omits the last-success line when no success time is known', () => {
    const wrapper = mountNote({ status: 'stale', failure_count: 1 })
    expect(wrapper.find('[data-testid="usage-freshness-note"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="usage-freshness-last-success"]').exists()).toBe(false)
  })

  it('omits the failure line for a zero or absent count', () => {
    expect(
      mountNote({ status: 'stale', failure_count: 0 }).find('[data-testid="usage-freshness-failures"]').exists()
    ).toBe(false)
    expect(
      mountNote({ status: 'stale' }).find('[data-testid="usage-freshness-failures"]').exists()
    ).toBe(false)
  })

  it('reports unknown when no reading ever succeeded', () => {
    const wrapper = mountNote({ status: 'unknown' })
    expect(wrapper.find('[data-testid="usage-freshness-status"]').text()).toBe(
      'admin.accounts.usageFreshness.unknown'
    )
    expect(wrapper.find('[data-testid="usage-freshness-note"]').attributes('title')).toBe(
      'admin.accounts.usageFreshness.unknownHint'
    )
    expect(wrapper.find('[data-testid="usage-freshness-last-success"]').exists()).toBe(false)
  })

  it('reports a local estimate for platforms without an upstream quota API', () => {
    const wrapper = mountNote({ status: 'estimated', source: 'local_estimate' })
    expect(wrapper.find('[data-testid="usage-freshness-status"]').text()).toBe(
      'admin.accounts.usageFreshness.estimated'
    )
    expect(wrapper.find('[data-testid="usage-freshness-note"]').attributes('title')).toBe(
      'admin.accounts.usageFreshness.estimatedHint'
    )
    expect(wrapper.find('[data-testid="usage-freshness-note"]').classes()).toContain('text-gray-500')
  })

  it('surfaces an in-flight explicit refresh even when the snapshot is fresh', () => {
    const wrapper = mountNote({
      status: 'fresh',
      refresh_in_flight: true,
      refresh_started_at: '2026-12-05T12:00:00Z'
    })
    expect(wrapper.find('[data-testid="usage-freshness-status"]').text()).toBe(
      'admin.accounts.usageFreshness.refreshing'
    )
    expect(wrapper.find('svg.animate-spin').exists()).toBe(true)
    expect(wrapper.find('[data-testid="usage-freshness-note"]').classes()).toContain('text-blue-600')
  })

  it('keeps the retained-success detail while a refresh of a stale reading runs', () => {
    const wrapper = mountNote({ ...STALE, refresh_in_flight: true })
    expect(wrapper.find('[data-testid="usage-freshness-status"]').text()).toBe(
      'admin.accounts.usageFreshness.refreshing'
    )
    expect(wrapper.find('[data-testid="usage-freshness-last-success"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="usage-freshness-failures"]').exists()).toBe(true)
  })

  it('does not claim a refresh is running when the flag is absent or false', () => {
    expect(mountNote(STALE).find('svg.animate-spin').exists()).toBe(false)
    expect(
      mountNote({ ...STALE, refresh_in_flight: false }).find('svg.animate-spin').exists()
    ).toBe(false)
  })
})