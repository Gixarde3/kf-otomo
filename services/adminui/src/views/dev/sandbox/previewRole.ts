import { computed, inject, provide, type ComputedRef, type InjectionKey } from 'vue'

import { useSessionStore } from '@/stores/session'

/**
 * Which roles the sandbox examples act as.
 *
 * The sandbox is admin-only, so an admin is the only person who ever opens it, yet
 * half of what the examples are for is showing what a lower role sees: no Save
 * button, no Grant, a read-only note. `SandboxView` lets the admin pick a role to
 * preview, provides it here, and every example reads its roles through this instead
 * of from the session. With no provider (a unit test mounting one example on its
 * own) it falls back to the real session, so an example works the same either way.
 *
 * This only changes what the sample screens draw. The router guard and the menu read
 * the real session and are not affected.
 */

const SANDBOX_ROLES: InjectionKey<ComputedRef<readonly string[]>> = Symbol('sandbox-roles')

export function provideSandboxRoles(roles: ComputedRef<readonly string[]>): void {
  provide(SANDBOX_ROLES, roles)
}

export function useSandboxRoles(): ComputedRef<readonly string[]> {
  const provided = inject(SANDBOX_ROLES, null)
  if (provided !== null) return provided
  const store = useSessionStore()
  return computed(() => store.roles)
}
