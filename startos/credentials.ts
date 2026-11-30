import { readFile, stat } from 'node:fs/promises'
import { join } from 'node:path'
import { i18n } from './i18n'
import { sdk } from './sdk'

/**
 * The Credentials health check: what the guard has baked, and whether
 * sending is off, ready, or authorized but not working.
 *
 * It used to say "Receive credential baked" and nothing more, which read the
 * same whether sending was off, on and working, or on with every payment
 * being refused. Only the Admin UI told those apart.
 *
 * Everything it needs is in `credentials/` on the main volume, where the
 * guard writes the two macaroons and a `status.json` meant for exactly this
 * ("so health checks need no socket round trip"). Only the files' sizes and
 * the status are read; a macaroon's contents never are.
 */

/** What the check goes by. */
export type CredentialsState = {
  /** `recv.macaroon` is there and not empty. */
  receive: boolean
  /** `spend.macaroon` likewise. It exists only while sending is authorized. */
  spend: boolean
  /** The guard's sending latch, or null when its status cannot be read. */
  sending: boolean | null
  /** The guard's caps check is registered with LND. */
  middleware: boolean
}

export type CredentialsVerdict =
  | 'waiting' // no receive credential yet
  | 'receive' // receiving works; nothing is known about sending
  | 'sending-off' // receiving works; sending is off, as it is by default
  | 'sending-on' // both credentials baked and the caps check registered
  | 'no-caps-check' // sending authorized, but LND would refuse every payment
  | 'no-spend-credential' // sending authorized, but nothing to pay with

/**
 * The caps check is asked about before the spend credential: without it LND
 * refuses the credential whether or not the file is there, so it is the
 * thing to name.
 */
export function judgeCredentials(s: CredentialsState): CredentialsVerdict {
  if (!s.receive) return 'waiting'
  if (s.sending === null) return 'receive'
  if (!s.sending) return 'sending-off'
  if (!s.middleware) return 'no-caps-check'
  if (!s.spend) return 'no-spend-credential'
  return 'sending-on'
}

const dir = () => sdk.volumes.main.subpath('./credentials')

const present = (file: string) =>
  stat(join(dir(), file)).then(
    (st) => st.isFile() && st.size > 0,
    () => false,
  )

export async function readCredentials(): Promise<CredentialsState> {
  // Missing, unreadable or not JSON all mean the same here: nothing is
  // known about sending, and the check says only what it can see.
  const status = await readFile(join(dir(), 'status.json'), 'utf8')
    .then((raw) => JSON.parse(raw) as Record<string, unknown> | null)
    .catch(() => null)
  return {
    receive: await present('recv.macaroon'),
    spend: await present('spend.macaroon'),
    sending:
      typeof status?.sending_enabled === 'boolean'
        ? status.sending_enabled
        : null,
    middleware: status?.middleware_registered === true,
  }
}

const notReady = (v: CredentialsVerdict) =>
  v === 'no-caps-check' || v === 'no-spend-credential'

/** How long sending has to stay not ready before the check says so. */
export const confirmAfterMs = 5_000

/**
 * The health check itself. A "sending is not ready" verdict is looked at
 * twice, a few seconds apart, before it is reported: the guard registers
 * its caps check and bakes the spend credential a moment after the receive
 * credential, at every start and whenever sending is authorized, and a poll
 * that lands in that moment would otherwise show a fault for the half
 * minute until the next one.
 */
export async function credentialsHealth(
  wait: (ms: number) => Promise<void> = (ms) =>
    new Promise((r) => setTimeout(r, ms)),
) {
  let verdict = judgeCredentials(await readCredentials())
  if (notReady(verdict)) {
    await wait(confirmAfterMs)
    verdict = judgeCredentials(await readCredentials())
  }
  switch (verdict) {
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
        message: i18n('Receive and spend credentials baked. Sending is on.'),
      } as const
    case 'no-caps-check':
      return {
        result: 'failure',
        message: i18n(
          "Receiving works, but sending does not: it is authorized, yet the guard's caps check is not registered with LND, so every payment is refused. See the System page of the Admin UI.",
        ),
      } as const
    case 'no-spend-credential':
      return {
        result: 'failure',
        message: i18n(
          'Receiving works, but sending does not: it is authorized, yet the spend credential has not been baked, so every payment is refused. See the System page of the Admin UI.',
        ),
      } as const
  }
}
