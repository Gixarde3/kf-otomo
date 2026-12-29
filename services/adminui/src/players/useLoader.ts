import { onBeforeUnmount, ref, type Ref } from 'vue'

import { describeFailure, type FailureMessage } from '@/api/messages'

/**
 * One request's state, in the order `ViewState` wants it: loading, failure, data.
 *
 * A reload aborts the one before it and a late answer from an aborted request is
 * dropped, so a slow first reply can never overwrite a newer one. `data` stays `null`
 * until a request has succeeded, and goes back to `null` on a failure: a failed reload
 * does not keep showing the previous answer, which `ViewState` relies on for a 403.
 */
export interface Loader<T> {
  data: Ref<T | null>
  loading: Ref<boolean>
  failure: Ref<FailureMessage | null>
  /** True once a request has been started, so a tab can load on first view only. */
  started: Ref<boolean>
  load: () => Promise<void>
}

export function useLoader<T>(fetcher: (signal: AbortSignal) => Promise<T>): Loader<T> {
  const data = ref<T | null>(null) as Ref<T | null>
  const loading = ref(false)
  const failure = ref<FailureMessage | null>(null)
  const started = ref(false)
  let controller: AbortController | null = null

  async function load(): Promise<void> {
    controller?.abort()
    const mine = new AbortController()
    controller = mine
    started.value = true
    loading.value = true
    failure.value = null
    try {
      const result = await fetcher(mine.signal)
      if (mine.signal.aborted) return
      data.value = result
    } catch (error) {
      if (mine.signal.aborted) return
      data.value = null
      failure.value = describeFailure(error)
    } finally {
      if (controller === mine) loading.value = false
    }
  }

  onBeforeUnmount(() => controller?.abort())

  return { data, loading, failure, started, load }
}
