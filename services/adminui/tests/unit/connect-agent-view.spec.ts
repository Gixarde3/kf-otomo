import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  agentSnippets,
  listCliTokens,
  mintCliToken,
  revokeCliToken,
  type CliToken,
} from '@/api/cliTokens'
import { ApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import ConnectAgentView from '@/views/account/ConnectAgentView.vue'

/**
 * The Connect an agent page: it offers only the roles the person holds, mints with a
 * code, shows the token once with paste-ready snippets, and lists and revokes tokens.
 * The API module is stubbed; the server's own rules are admin_auth's tests.
 */

vi.mock('@/api/cliTokens', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/cliTokens')>()
  return { ...actual, mintCliToken: vi.fn(), listCliTokens: vi.fn(), revokeCliToken: vi.fn() }
})

vi.mock('@/api/env', () => ({ envConfig: () => ({ environment: 'staging' }) }))

const mockMint = vi.mocked(mintCliToken)
const mockList = vi.mocked(listCliTokens)
const mockRevoke = vi.mocked(revokeCliToken)

const ROW: CliToken = {
  id: 'tok-1',
  agent: 'claude-code',
  role: 'live_ops',
  status: 'active',
  createdAt: '2026-11-07T00:00:00Z',
  expiresAt: '2026-11-07T01:00:00Z',
  revokedAt: null,
}

const STUBS = {
  IonPage: { template: '<div><slot /></div>' },
  IonHeader: { template: '<div><slot /></div>' },
  IonToolbar: { template: '<div><slot /></div>' },
  IonMenuButton: true,
  IonContent: { template: '<div><slot /></div>' },
  IonSpinner: true,
  IonButton: {
    props: ['disabled', 'type'],
    emits: ['click'],
    template:
      '<button :type="type ?? \'button\'" :disabled="disabled" @click="$emit(\'click\')"><slot /></button>',
  },
}

function mountAs(roles: string[]) {
  setActivePinia(createPinia())
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'
  return mount(ConnectAgentView, { global: { stubs: STUBS } })
}

beforeEach(() => {
  vi.clearAllMocks()
  mockList.mockResolvedValue([])
})

describe('Connect an agent', () => {
  it('offers only roles at or below the person’s own', async () => {
    const wrapper = mountAs(['live_ops'])
    await flushPromises()
    const options = wrapper.findAll('[data-testid="agent-role"] option').map((o) => o.text())
    expect(options).toEqual(['viewer', 'live_ops'])
  })

  it('mints with a code, shows the token once with snippets, and never keeps the code', async () => {
    mockMint.mockResolvedValue({ ...ROW, token: 'tok.en.value', expiresIn: 3600 })
    mockList.mockResolvedValueOnce([]).mockResolvedValueOnce([ROW])
    const wrapper = mountAs(['live_ops'])
    await flushPromises()

    const mintButton = wrapper.get('[data-testid="agent-mint"]')
    expect(mintButton.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="agent-code"]').setValue('123456')
    await wrapper.get('[data-testid="agent-form"]').trigger('submit')
    await flushPromises()

    expect(mockMint).toHaveBeenCalledWith({
      agent: 'claude-code',
      role: 'viewer',
      ttlSeconds: 3600,
      code: '123456',
    })
    expect(wrapper.get('[data-testid="agent-token"]').text()).toBe('tok.en.value')
    expect(wrapper.get('[data-testid="agent-shell"]').text()).toContain(
      "export OTOMO_TOKEN_STAGING='tok.en.value'",
    )
    expect(wrapper.get('[data-testid="agent-mcp"]').text()).toContain('"--env"')
    expect((wrapper.get('[data-testid="agent-code"]').element as HTMLInputElement).value).toBe('')
    expect(wrapper.text()).toContain('shown only once')
  })

  it('shows a refused code and keeps the form', async () => {
    mockMint.mockRejectedValue(
      new ApiError({
        status: 422,
        code: 'invalid_code',
        message: 'the code is not valid',
        requestId: 'r',
      }),
    )
    const wrapper = mountAs(['viewer'])
    await flushPromises()
    await wrapper.get('[data-testid="agent-code"]').setValue('000000')
    await wrapper.get('[data-testid="agent-form"]').trigger('submit')
    await flushPromises()
    expect(wrapper.find('[data-testid="agent-token"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('That code is not valid')
  })

  it('lists tokens and revokes one', async () => {
    mockList.mockResolvedValueOnce([ROW]).mockResolvedValueOnce([{ ...ROW, status: 'revoked' }])
    mockRevoke.mockResolvedValue()
    const wrapper = mountAs(['admin'])
    await flushPromises()
    await wrapper.get('[data-testid="agent-revoke-tok-1"]').trigger('click')
    await flushPromises()
    expect(mockRevoke).toHaveBeenCalledWith('tok-1')
    expect(wrapper.find('[data-testid="agent-revoke-tok-1"]').exists()).toBe(false)
  })
})

describe('agentSnippets', () => {
  it('names live as a production environment', () => {
    const { shell, mcp } = agentSnippets('t', 'live', 'https://admin.example.com')
    expect(shell).toContain('--kind production')
    expect(JSON.parse(mcp).mcpServers['otomo-live'].env.OTOMO_TOKEN_LIVE).toBe('t')
  })
})
