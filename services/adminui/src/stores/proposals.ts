import { defineStore } from 'pinia'
import { ref } from 'vue'

import { listProposals } from '@/api/config'

/**
 * What the shell needs to know about change proposals: how many are waiting, which
 * channels route live_ops through them. Both ride on `GET /proposals`, so one cheap
 * request (limit 1, pending) answers them.
 *
 * The count is advisory. A failed refresh keeps the last number rather than
 * showing an error in the menu: the Review page reports its own failures, and a
 * badge that flickered to nothing whenever the network blinked would train people
 * to ignore it.
 */
export const useProposalsStore = defineStore('proposals', () => {
  const pendingCount = ref(0)
  const approvalChannels = ref<string[]>([])

  async function refresh(): Promise<void> {
    try {
      const page = await listProposals({ status: 'pending', limit: 1 })
      pendingCount.value = page.pendingCount
      approvalChannels.value = page.approvalChannels
    } catch {
      // Advisory: see above.
    }
  }

  /** Adopt numbers a page has just read, so the badge follows what the page shows. */
  function adopt(count: number, channels: string[]): void {
    pendingCount.value = count
    approvalChannels.value = channels
  }

  function reset(): void {
    pendingCount.value = 0
    approvalChannels.value = []
  }

  return { pendingCount, approvalChannels, refresh, adopt, reset }
})
