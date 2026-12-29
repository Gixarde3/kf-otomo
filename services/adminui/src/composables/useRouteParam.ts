import { ref, watch, type Ref } from 'vue'
import { useRoute } from 'vue-router'

/**
 * A route parameter that keeps its last non-empty value.
 *
 * Ionic keeps a page alive in its navigation stack after the person moves on, and the route that
 * page reads then belongs to the next page: its parameter turns empty (or names nothing of this
 * page's). A page that followed that would reload itself for "nothing" behind the page on screen,
 * answering errors (a `GET .../players/` with no id) and, worse, reading lists unfiltered. This
 * follows the parameter only while it has a value.
 */
export function useRouteParam(name: string): Ref<string> {
  const route = useRoute()
  const read = (): string => {
    const raw = route.params[name]
    return typeof raw === 'string' ? raw : Array.isArray(raw) ? (raw[0] ?? '') : ''
  }
  const value = ref(read())
  watch(
    () => route.params[name],
    () => {
      const next = read()
      if (next !== '') value.value = next
    },
  )
  return value
}
