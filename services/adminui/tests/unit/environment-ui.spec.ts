import { flushPromises, mount, shallowMount } from '@vue/test-utils'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { defineComponent } from 'vue'
import { createMemoryHistory, createRouter, type RouteRecordRaw, type Router } from 'vue-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { LOCAL_SCOPE, resetClient } from '@/api/client'
import { installGuards } from '@/auth/guard'
import { routes } from '@/router'
import AppShell from '@/components/AppShell.vue'
import EnvironmentGuard from '@/components/EnvironmentGuard.vue'
import EnvironmentSwitcher from '@/components/EnvironmentSwitcher.vue'
import { clearToasts, activeToasts, useToast, setToastEnvironment } from '@/composables/useToast'
import {
  describeProfile,
  environmentBanner,
  needsProductionConfirm,
  plainName,
  profileOf,
} from '@/shell/environment'
import { environmentFromSearch, environmentHref } from '@/shell/selection'
import { setLocationAssigner, useEnvironmentStore } from '@/stores/environment'
import { useSessionStore } from '@/stores/session'
import LoginView from '@/views/auth/LoginView.vue'

const env = vi.hoisted(() => ({ environment: 'live' }))

vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return {
    ...actual,
    envConfig: () => ({ ...actual.envConfig(), environment: env.environment }),
  }
})

const Blank = defineComponent({ template: '<div />' })

function shellRouter(): Router {
  const records: RouteRecordRaw[] = [{ path: '/dashboard', component: Blank }]
  return createRouter({ history: createMemoryHistory(), routes: records })
}

function freshPinia(): Pinia {
  const pinia = createPinia()
  setActivePinia(pinia)
  return pinia
}

function row(
  name: string,
  kind: 'production' | 'staging' | 'dev',
  local: boolean,
  reachable = true,
) {
  return {
    name,
    kind,
    label: kind === 'production' ? 'Live game' : 'Test copy of the game',
    local,
    reachable,
    unreachableSince: reachable ? null : '2026-11-07T09:12:00Z',
  }
}

beforeEach(() => {
  resetClient()
  env.environment = 'live'
  setLocationAssigner(null)
  clearToasts()
  setToastEnvironment(null)
})

afterEach(() => {
  setToastEnvironment(null)
})

describe('the words for environments', () => {
  it('maps env.json’s live and the gateway’s production to the same thing', () => {
    expect(profileOf('live')).toBe('production')
    expect(profileOf('production')).toBe('production')
    expect(profileOf('staging')).toBe('staging')
    expect(profileOf('dev')).toBe('dev')
    expect(profileOf('mystery')).toBe('unknown')
  })

  it('uses plain language, with the engineering word kept beside it', () => {
    expect(plainName('production')).toBe('the live game')
    expect(plainName('staging')).toBe('the test copy of the game')
    expect(describeProfile('production')).toContain('live game')
    expect(describeProfile('staging')).toContain('test copy of the game')
  })

  it('asks for the word in production and for anything it cannot identify', () => {
    expect(needsProductionConfirm('production')).toBe(true)
    expect(needsProductionConfirm('unknown')).toBe(true)
    expect(needsProductionConfirm('staging')).toBe(false)
    expect(needsProductionConfirm('dev')).toBe(false)
  })

  it('banners never rely on colour alone: each kind says its own word', () => {
    expect(environmentBanner('production').text).toMatch(/^PRODUCTION/)
    expect(environmentBanner('staging').text).toMatch(/^STAGING/)
    expect(environmentBanner('production').kind).toBe('danger')
    expect(environmentBanner('staging').kind).toBe('staging')
    expect(environmentBanner('nonsense').kind).toBe('danger')
  })
})

describe('the address', () => {
  it('reads ?env, ignoring anything that is not a registry-shaped name', () => {
    expect(environmentFromSearch('?env=staging')).toBe('staging')
    expect(environmentFromSearch('?x=1&env=lab-2')).toBe('lab-2')
    expect(environmentFromSearch('')).toBeNull()
    expect(environmentFromSearch('?env=../etc')).toBeNull()
    expect(environmentFromSearch('?env=Staging')).toBeNull()
    expect(environmentFromSearch('?env=http://evil')).toBeNull()
  })

  it('builds the other environment’s address under the app’s base', () => {
    expect(environmentHref('/admin/', 'staging')).toBe('/admin/dashboard?env=staging')
    expect(environmentHref('/admin', null)).toBe('/admin/dashboard')
  })

  it('keeps ?env on every in-app navigation of a relayed environment', async () => {
    const pinia = freshPinia()
    const testRoutes = routes.map((r) => ({ ...r, component: Blank })) as RouteRecordRaw[]
    const router = createRouter({ history: createMemoryHistory(), routes: testRoutes })
    installGuards(router)
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    useSessionStore(pinia).status = 'anonymous'

    await router.push('/login')
    expect(router.currentRoute.value.query.env).toBe('staging')
    await router.push({ path: '/login', query: { env: 'other' } })
    expect(router.currentRoute.value.query.env).toBe('staging')
  })

  it('leaves the local environment’s addresses alone', async () => {
    const pinia = freshPinia()
    const testRoutes = routes.map((r) => ({ ...r, component: Blank })) as RouteRecordRaw[]
    const router = createRouter({ history: createMemoryHistory(), routes: testRoutes })
    installGuards(router)
    useEnvironmentStore(pinia).choose(null)
    useSessionStore(pinia).status = 'anonymous'
    await router.push('/login')
    expect(router.currentRoute.value.query.env).toBeUndefined()
  })
})

describe('the switcher', () => {
  function mountSwitcher(pinia: Pinia) {
    return mount(EnvironmentSwitcher, { global: { plugins: [pinia] } })
  }

  it('is not there on an installation with one environment', () => {
    const pinia = freshPinia()
    useEnvironmentStore(pinia).choose(null)
    expect(mountSwitcher(pinia).find('[data-testid="environment-switcher"]').exists()).toBe(false)
  })

  it('lists the environments in plain words, with the engineering word beside each', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose(null)
    store.entries = [row('production', 'production', true), row('staging', 'staging', false)]
    const options = mountSwitcher(pinia)
      .findAll('option')
      .map((o) => o.text())
    expect(options).toEqual(['Live game — production', 'Test copy of the game — staging'])
  })

  it('says which are not reachable, and since when', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose(null)
    store.entries = [row('production', 'production', true), row('staging', 'staging', false, false)]
    const text = mountSwitcher(pinia).findAll('option')[1].text()
    expect(text).toContain('not reachable since')
  })

  it('opens the chosen environment by address, and the live one with no parameter', async () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose(null)
    store.entries = [row('production', 'production', true), row('staging', 'staging', false)]
    const opened: string[] = []
    setLocationAssigner((href) => opened.push(href))

    const wrapper = mountSwitcher(pinia)
    await wrapper.get('select').setValue('staging')
    expect(opened).toEqual(['/dashboard?env=staging'])

    store.choose('staging')
    store.entries = [row('production', 'production', true), row('staging', 'staging', false)]
    const onStaging = mountSwitcher(pinia)
    await onStaging.get('select').setValue('production')
    expect(opened[1]).toBe('/dashboard')
  })

  it('has a tooltip that explains what the current environment is', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    store.reported = { name: 'staging', kind: 'staging', label: 'Test copy of the game' }
    expect(mountSwitcher(pinia).get('label').attributes('title')).toContain('test copy of the game')
  })
})

describe('the banner', () => {
  function banner(pinia: Pinia) {
    const wrapper = shallowMount(AppShell, { global: { plugins: [shellRouter(), pinia] } })
    return wrapper.get('[data-environment-banner]')
  }

  it('follows what the server reported, not what was asked for', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    expect(banner(pinia).text()).toContain('STAGING')
    expect(banner(pinia).classes()).toContain('shell__banner--staging')

    store.reported = { name: 'staging', kind: 'production', label: 'Live game' }
    expect(banner(pinia).text()).toContain('PRODUCTION')
    expect(banner(pinia).classes()).toContain('shell__banner--danger')
  })

  it('is production-red for the live game, and has the word PRODUCTION in it', () => {
    const pinia = freshPinia()
    useEnvironmentStore(pinia).choose(null)
    const b = banner(pinia)
    expect(b.text()).toContain('PRODUCTION')
    expect(b.classes()).toContain('shell__banner--danger')
  })

  it('is present without any session (the sign-in screens)', () => {
    const pinia = freshPinia()
    useEnvironmentStore(pinia).choose('staging')
    expect(useSessionStore(pinia).status).toBe('unknown')
    expect(banner(pinia).text()).toContain('STAGING')
  })
})

describe('the blocking and unreachable states', () => {
  function mountGuard(pinia: Pinia) {
    return mount(EnvironmentGuard, {
      global: {
        plugins: [pinia],
        stubs: { IonButton: { template: '<button v-bind="$attrs"><slot /></button>' } },
      },
    })
  }

  it('shows nothing while the environment is fine', () => {
    const pinia = freshPinia()
    useEnvironmentStore(pinia).choose(null)
    expect(mountGuard(pinia).find('section').exists()).toBe(false)
  })

  it('blocks a mismatch with an alert that says what disagrees, and offers the other environment', async () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    store.entries = [row('production', 'production', true), row('staging', 'staging', false)]
    store.reported = { name: 'production', kind: 'production', label: 'Live game' }
    store.verification = 'mismatch'
    const opened: string[] = []
    setLocationAssigner((href) => opened.push(href))

    const wrapper = mountGuard(pinia)
    const alert = wrapper.get('[data-testid="environment-mismatch"]')
    expect(alert.attributes('role')).toBe('alert')
    expect(alert.text()).toContain('the test copy of the game')
    expect(alert.text()).toContain('the live game')
    await alert.get('button').trigger('click')
    expect(opened).toEqual(['/dashboard'])
  })

  it('says the environment is unreachable since a time, with a retry', async () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    store.unreachable = { since: new Date(2026, 10, 7, 9, 12), code: 'env_unreachable' }

    const wrapper = mountGuard(pinia)
    const state = wrapper.get('[data-testid="environment-unreachable"]')
    expect(state.text()).toMatch(/unreachable since \d{1,2}:12/)
    expect(state.text()).toContain('Check the tunnel')
    expect(state.text()).toContain('The other environment is not affected')

    const verify = vi.spyOn(store, 'verify').mockResolvedValue(undefined)
    await wrapper.get('[data-testid="environment-retry"]').trigger('click')
    await flushPromises()
    expect(verify).toHaveBeenCalledTimes(1)
  })

  it('does not block the shell’s header: the switcher stays outside it', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    store.unreachable = { since: new Date(), code: 'env_unreachable' }
    const shell = shallowMount(AppShell, { global: { plugins: [shellRouter(), pinia] } })
    // The header (with the switcher) and the state are siblings; only the page is hidden.
    expect(shell.find('[data-environment-banner]').exists()).toBe(true)
    expect(shell.findComponent(EnvironmentSwitcher).exists()).toBe(true)
  })
})

describe('sign-in per environment', () => {
  const stubs = {
    IonPage: { template: '<div><slot /></div>' },
    IonContent: { template: '<div><slot /></div>' },
    IonCard: { template: '<div><slot /></div>' },
    IonCardContent: { template: '<div><slot /></div>' },
    IonList: { template: '<div><slot /></div>' },
    IonItem: { template: '<div><slot /></div>' },
    IonInput: true,
    IonButton: true,
    IonSpinner: true,
    BrandLogo: true,
  }

  it('says which environment the sign-in is for when there is more than one', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    store.choose('staging')
    store.reported = { name: 'staging', kind: 'staging', label: 'Test copy of the game' }
    const wrapper = shallowMount(LoginView, { global: { plugins: [shellRouter(), pinia], stubs } })
    expect(wrapper.html()).toContain('Sign in to Test copy of the game')
    expect(wrapper.html()).toContain('Each environment has its own accounts')
  })

  it('is unchanged on an installation with a single environment', () => {
    const pinia = freshPinia()
    useEnvironmentStore(pinia).choose(null)
    const wrapper = shallowMount(LoginView, { global: { plugins: [shellRouter(), pinia], stubs } })
    expect(wrapper.html()).toContain('Admin console')
    expect(wrapper.html()).not.toContain('Sign in to')
  })
})

describe('success toasts', () => {
  it('name the environment when there is more than one to mix up', () => {
    setToastEnvironment('Live game (production)')
    useToast().success('Maintenance saved')
    useToast().error('Could not save')
    const messages = activeToasts().value.map((t) => t.message)
    expect(messages).toContain('Maintenance saved — Live game (production)')
    // Only successes: a failure is about the call that failed, which the page names.
    expect(messages).toContain('Could not save')
  })

  it('are exactly what was written on an installation with one environment', () => {
    useToast().success('Maintenance saved')
    expect(activeToasts().value.map((t) => t.message)).toEqual(['Maintenance saved'])
  })
})

describe('the local scope', () => {
  it('is the page’s default', () => {
    const pinia = freshPinia()
    const store = useEnvironmentStore(pinia)
    expect(store.scope).toEqual(LOCAL_SCOPE)
    expect(store.chosen).toBe(false)
  })
})
