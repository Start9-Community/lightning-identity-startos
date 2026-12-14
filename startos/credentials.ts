import { readFile, stat } from 'node:fs/promises'
import { join } from 'node:path'
import { i18n } from './i18n'
import { sdk } from './sdk'

/**
 * The Credentials health check: whether the guard has baked the receive
 * credential, and whether sending is off or on.
 *
 * Everything it needs is in `credentials/` on the main volume, where the
 * guard writes the macaroon and a `status.json` meant for exactly this ("so
 * health checks need no socket round trip"). Only the file's size and the
 * status are read; the macaroon's contents never are.
 *
 * There is no credential for sending to look for. Since 0.2.0:0 the guard
 * makes every payment itself, so sending is a setting of the guard's and
 * nothing more: on means it pays what it is asked to, within its caps.
 */

/** What the check goes by. */
export type CredentialsState = {
  /** `recv.macaroon` is there and not empty. */
  receive: boolean
  /** The guard's sending latch, or null when its status cannot be read. */
  sending: boolean | null
}

export type CredentialsVerdict =
  | 'waiting' // no receive credential yet
  | 'receive' // receiving works; nothing is known about sending
  | 'sending-off' // receiving works; sending is off, as it is by default
  | 'sending-on' // receiving works, and the guard pays within its caps

export function judgeCredentials(s: CredentialsState): CredentialsVerdict {
  if (!s.receive) return 'waiting'
  if (s.sending === null) return 'receive'
  return s.sending ? 'sending-on' : 'sending-off'
}

const dir = () => sdk.volumes.main.subpath('./credentials')

const present = (file: string) =>
  stat(join(dir(), file)).then(
    (st) => st.isFile() && st.size > 0,
    () => false,
  )

/**
 * The guard's published status, or null. Missing, unreadable or not JSON all
 * mean the same: nothing is known.
 */
export const readGuardStatus = () =>
  readFile(join(dir(), 'status.json'), 'utf8')
    .then((raw) => JSON.parse(raw) as Record<string, unknown> | null)
    .catch(() => null)

export async function readCredentials(): Promise<CredentialsState> {
  // With no status nothing is known about sending, and the check says only
  // what it can see.
  const status = await readGuardStatus()
  return {
    receive: await present('recv.macaroon'),
    sending:
      typeof status?.sending_enabled === 'boolean'
        ? status.sending_enabled
        : null,
  }
}

/** The health check itself. */
export async function credentialsHealth() {
  switch (judgeCredentials(await readCredentials())) {
    case 'waiting':
      return {
        result: 'failure',
        message: i18n(
          'Waiting for LND to unlock so the guard can bake the receive credential',
        ),
      } as const
    case 'receive':
      return {
        result: 'success',
        message: i18n('Receive credential baked'),
      } as const
    case 'sending-off':
      return {
        result: 'success',
        message: i18n('Receive credential baked. Sending is off.'),
      } as const
    case 'sending-on':
      return {
        result: 'success',
        message: i18n('Receive credential baked. Sending is on.'),
      } as const
  }
}
