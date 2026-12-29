import { request } from '@/api/client'
import { nullableStr, num, objectIn, recordsIn, str } from '@/api/shape'

/**
 * Agent hand-off tokens, coded against admin_auth's `/api/admin/auth/cli-tokens`.
 *
 * A signed-in person mints a short-lived token for a coding agent or the `otomo` CLI,
 * so the agent never holds a password or a TOTP code. Minting needs this browser
 * session plus a fresh authenticator code; the token is shown once and never again —
 * the list carries only its label, role and state.
 */

const BASE = '/api/admin/auth/cli-tokens'

export interface CliToken {
  id: string
  agent: string
  role: string
  status: 'active' | 'expired' | 'revoked'
  createdAt: string
  expiresAt: string
  revokedAt: string | null
}

export interface MintedCliToken extends CliToken {
  /** The bearer token itself. Shown once; never stored by the console. */
  token: string
  expiresIn: number
}

export interface MintCliTokenInput {
  agent: string
  role: string
  ttlSeconds: number
  code: string
}

function readToken(row: Record<string, unknown>): CliToken {
  const status = str(row.status)
  return {
    id: str(row.id),
    agent: str(row.agent),
    role: str(row.role),
    status: status === 'active' || status === 'revoked' ? status : 'expired',
    createdAt: str(row.created_at),
    expiresAt: str(row.expires_at),
    revokedAt: nullableStr(row.revoked_at),
  }
}

/** Mints a token. A wrong code is `422 invalid_code`; no factor is `403 mfa_required`. */
export async function mintCliToken(input: MintCliTokenInput): Promise<MintedCliToken> {
  const body = objectIn(
    await request<unknown>(BASE, {
      method: 'POST',
      body: {
        agent: input.agent,
        role: input.role,
        ttl_seconds: input.ttlSeconds,
        code: input.code,
      },
    }),
    BASE,
  )
  return { ...readToken(body), token: str(body.token), expiresIn: num(body.expires_in) }
}

/** The caller's tokens, newest first: live ones and a week of history. */
export async function listCliTokens(): Promise<CliToken[]> {
  return recordsIn(await request<unknown>(BASE), 'tokens', BASE).map(readToken)
}

/** Revokes one token; revoking an already revoked one succeeds too. */
export async function revokeCliToken(id: string): Promise<void> {
  await request<void>(`${BASE}/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** The shell lines and `.mcp.json` a person pastes for their agent. */
export function agentSnippets(
  token: string,
  environment: string,
  origin: string,
): { shell: string; mcp: string } {
  const kind = environment === 'live' ? 'production' : environment
  const name = environment
  const envVar = `OTOMO_TOKEN_${name.toUpperCase()}`
  const shell = [
    `otomo envs add ${name} --url ${origin} --kind ${kind}`,
    `export ${envVar}='${token}'`,
    `otomo auth status --env ${name}`,
  ].join('\n')
  const mcp = JSON.stringify(
    {
      mcpServers: {
        [`otomo-${name}`]: {
          command: 'otomo',
          args: ['mcp', '--env', name],
          env: { [envVar]: token },
        },
      },
    },
    null,
    2,
  )
  return { shell, mcp }
}
