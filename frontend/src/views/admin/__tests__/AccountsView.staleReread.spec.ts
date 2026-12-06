import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

import AccountsView from '../AccountsView.vue'

// QUOTA-01f: bounded display-side re-read. A stale envelope earns ONE delayed
// passive re-read per stale episode, so a newly collected figure is not hidden
// behind the 5-minute batch cache. These cases pin the bound (no loop), the
// episode reset, the cache invalidation and the unmount cleanup.

const {
  listAccounts,
  listWithEtag,
  getBatchTodayStats,
  getBatchUsage,
  getUpstreamBillingProbeSettings,
  getAllProxies,
  getAllGroups
} = vi.hoisted(() => ({
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getBatchUsage: vi.fn(),
  getUpstreamBillingProbeSettings: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: listAccounts,
      listWithEtag,
      getBatchTodayStats,
      getBatchUsage,
      getUpstreamBillingProbeSettings,
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn()
    },
    proxies: { getAllWithCount: getAllProxies },
    groups: { getAll: getAllGroups }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError: vi.fn(), showWarning: vi.fn(), showSuccess: vi.fn(), showInfo: vi.fn() })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ token: 'test-token', isSimpleMode: false })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const DataTableStub = defineComponent({
  props: { data: { type: Array, default: () => [] }, loading: Boolean },
  template: `
    <div>
      <template v-if="!loading"><div v-for="row in data" :key="row.id" :data-account-name="row.name">
        <slot name="cell-name" :row="row" :value="row.name" />
        <slot name="cell-usage" :row="row" />
      </div></template>
    </div>
  `
})

function mountView() {
  return mount(AccountsView, {
    attachTo: document.body,
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: { template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>' },
        DataTable: DataTableStub,
        AccountTableActions: { template: '<div><slot name="after" /></div>' },
        AccountTableFilters: true,
        AccountBulkActionsBar: true,
        Pagination: true,
        ConfirmDialog: true,
        AccountActionMenu: true,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: false,
        UpstreamBillingRateCell: true,
        HelpTooltip: true,
        Icon: true,
        Teleport: true
      }
    }
  })
}

const accountRow = {
  id: 42,
  name: 'stale reread row',
  platform: 'anthropic',
  type: 'oauth',
  status: 'active',
  schedulable: true,
  concurrency: 2,
  priority: 1,
  group_ids: [7],
  extra: {},
  credentials: {}
}

const staleUsage = {
  five_hour: { utilization: 21 },
  freshness: { status: 'stale', last_success_at: '2026-12-06T00:00:00Z', failure_count: 2 }
}
const freshUsage = {
  five_hour: { utilization: 44 },
  freshness: { status: 'fresh', last_success_at: '2026-12-06T00:01:00Z' }
}
const noEnvelopeUsage = { five_hour: { utilization: 33 } }

const usageResponse = (usage: unknown) => ({ usage: { '42': usage }, errors: {} })

// The stale re-read delay is 2000ms; the batch debounce is 0ms.
const REREAD_DELAY = 2000

async function mountWith(usage: unknown) {
  getBatchUsage.mockResolvedValue(usageResponse(usage))
  const wrapper = mountView()
  await flushPromises()
  await vi.advanceTimersByTimeAsync(1)
  await flushPromises()
  return wrapper
}

describe('admin AccountsView bounded stale usage re-read (QUOTA-01f)', () => {
  beforeEach(() => {
    localStorage.clear()
    // Keep the unrelated auto-refresh timer out of the call counts.
    localStorage.setItem('account-auto-refresh', JSON.stringify({ enabled: false, interval_seconds: 60 }))
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    vi.spyOn(window, 'matchMedia').mockImplementation(() => ({
      matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn()
    }) as unknown as MediaQueryList)
    listAccounts.mockReset().mockResolvedValue({ items: [accountRow], total: 1, page: 1, page_size: 20, pages: 1 })
    listWithEtag.mockReset().mockResolvedValue({ notModified: true, etag: 'stale-etag', data: null })
    getBatchTodayStats.mockReset().mockResolvedValue({ stats: {} })
    getBatchUsage.mockReset()
    getUpstreamBillingProbeSettings.mockReset().mockResolvedValue({ enabled: true })
    getAllProxies.mockReset().mockResolvedValue([])
    getAllGroups.mockReset().mockResolvedValue([{ id: 7, name: 'claude', platform: 'anthropic' }])
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('re-reads a stale snapshot exactly once, passively, and then stops', async () => {
    const wrapper = await mountWith(staleUsage)
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    expect(getBatchUsage).toHaveBeenLastCalledWith([42], false)

    // The bounded re-read fires after the delay and must be passive (force=false).
    await vi.advanceTimersByTimeAsync(REREAD_DELAY)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(2)
    expect(getBatchUsage).toHaveBeenLastCalledWith([42], false)

    // The second response is still stale: the episode already spent its one
    // automatic re-read, so there must be no third call - this is the bound.
    await vi.advanceTimersByTimeAsync(REREAD_DELAY * 5)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('invalidates the cached entry so the re-read is not served the same stale snapshot', async () => {
    const wrapper = await mountWith(staleUsage)
    // A fresh figure arrives on the re-read; the page must show it rather than
    // the cached stale one for the rest of the 5-minute TTL.
    getBatchUsage.mockResolvedValue(usageResponse(freshUsage))
    await vi.advanceTimersByTimeAsync(REREAD_DELAY)
    await flushPromises()
    const cell = wrapper.findComponent({ name: 'AccountUsageCell' })
    expect(cell.props('batchedUsage').five_hour.utilization).toBe(44)
    expect(cell.props('batchedUsage').freshness.status).toBe('fresh')
    wrapper.unmount()
  })

  it('never schedules a re-read for a fresh envelope', async () => {
    const wrapper = await mountWith(freshUsage)
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(REREAD_DELAY * 5)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('never schedules a re-read when the envelope is absent (older backend)', async () => {
    const wrapper = await mountWith(noEnvelopeUsage)
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(REREAD_DELAY * 5)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('resets the episode after a non-stale reading, allowing one later re-read', async () => {
    const wrapper = await mountWith(staleUsage)
    await vi.advanceTimersByTimeAsync(REREAD_DELAY)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(2)

    // A forced refresh returns a fresh reading, which ends the stale episode.
    getBatchUsage.mockResolvedValue(usageResponse(freshUsage))
    const cell = wrapper.findComponent({ name: 'AccountUsageCell' })
    cell.props('requestBatchedUsage')(cell.props('account'), { force: true })
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(3)
    expect(getBatchUsage).toHaveBeenLastCalledWith([42], true)

    // A later stale snapshot earns exactly one more automatic re-read.
    getBatchUsage.mockResolvedValue(usageResponse(staleUsage))
    cell.props('requestBatchedUsage')(cell.props('account'), { force: true })
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(4)
    await vi.advanceTimersByTimeAsync(REREAD_DELAY)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(5)
    await vi.advanceTimersByTimeAsync(REREAD_DELAY * 5)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(5)
    wrapper.unmount()
  })

  it('clears the pending re-read on unmount', async () => {
    const wrapper = await mountWith(staleUsage)
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    await vi.advanceTimersByTimeAsync(REREAD_DELAY * 5)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
  })

  it('keeps an explicit refresh forced and does not treat it as the automatic re-read', async () => {
    const wrapper = await mountWith(staleUsage)
    const cell = wrapper.findComponent({ name: 'AccountUsageCell' })
    cell.props('requestBatchedUsage')(cell.props('account'), { force: true })
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(getBatchUsage).toHaveBeenLastCalledWith([42], true)
    wrapper.unmount()
  })
})