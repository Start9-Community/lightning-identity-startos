import { randomBytes } from 'node:crypto'
import { mkdir, writeFile } from 'node:fs/promises'
import { dirname } from 'node:path'
import { readGuardStatus } from '../credentials'
import { i18n } from '../i18n'
import { sdk } from '../sdk'

const { InputSpec, Value } = sdk
const minCapSat = 0
const maxPaymentSat = 100_000_000
const max24hSat = 1_000_000_000
const inFlight = { min: 1, max: 128 }
const waitSeconds = { min: 5, max: 300 }

/**
 * The sending ceremony. This action is the only way to enable sending or to
 * raise a cap: it writes an authorization into `guard/` on the main volume, a
 * directory only the guard subcontainer mounts, so nothing reachable over
 * HTTP can forge it. Lowering caps and disabling are one click in the Admin
 * UI (the safe direction is free). The guard consumes the file within
 * seconds and reports the caps it enforces. Nothing is baked: the guard makes
 * every payment itself, and this decides whether and how much. Two limits of
 * the guard's own travel with the caps, for an operator who wants them other
 * than they are: how many payments it follows at once, and how long a caller
 * waits for one.
 */
export const authorizeSending = sdk.Action.withInput(
  'authorize-sending',
  async () => ({
    name: i18n('Authorize Sending'),
    description: i18n(
      'Enable Nostr Wallet Connect payments from your node, with hard caps the guard enforces on every payment it makes, or change those caps. Disabling and lowering can also be done in the Admin UI; enabling and raising only here.',
    ),
    warning: i18n(
      'While sending is enabled, apps paired over NWC with the pay_invoice permission can spend from your node up to these caps.',
    ),
    allowedStatuses: 'any',
    group: null,
    visibility: 'enabled',
  }),
  InputSpec.of({
    enabled: Value.toggle({
      name: i18n('Sending enabled'),
      description: i18n(
        'Off refuses every new payment. Payments already in flight run to their end.',
      ),
      // Never on by itself: sending is turned on by the operator's own hand.
      default: false,
      warning: null,
    }),
    maxPaymentSat: Value.number({
      name: i18n('Maximum per payment (sats)'),
      description: i18n(
        'A single payment, including its fee reserve, may not exceed this.',
      ),
      required: true,
      default: 25000,
      min: minCapSat,
      max: maxPaymentSat,
      integer: true,
      step: null,
      units: 'sats',
      placeholder: null,
      warning: null,
    }),
    max24hSat: Value.number({
      name: i18n('Maximum per 24 hours (sats)'),
      description: i18n(
        'Everything sent in any rolling 24-hour window may not exceed this. Must be at least the per-payment maximum.',
      ),
      required: true,
      default: 100000,
      min: minCapSat,
      max: max24hSat,
      integer: true,
      step: null,
      units: 'sats',
      placeholder: null,
      warning: null,
    }),
    maxPaymentsInFlight: Value.number({
      name: i18n('Payments in flight at once'),
      description: i18n(
        'How many payments the guard follows at once before it refuses another. What can be out at once is bounded by the 24-hour maximum whatever this is. Leave empty for the default, 32.',
      ),
      required: false,
      default: 32,
      ...inFlight,
      integer: true,
      step: null,
      units: null,
      placeholder: null,
      warning: null,
    }),
    payWaitSeconds: Value.number({
      name: i18n('Wait for a payment (seconds)'),
      description: i18n(
        'How long a wallet waits for a payment before it is told that the payment is still in flight. The payment goes on either way. Leave empty for the default, 75.',
      ),
      required: false,
      default: 75,
      ...waitSeconds,
      integer: true,
      step: null,
      units: 'seconds',
      placeholder: null,
      warning: null,
    }),
  }),
  // Prefill preserves disabled sending and zero caps.
  async () => {
    const status = await readGuardStatus()
    // A new guard reports both caps at zero, and that is nothing an
    // operator chose: the caps then open on their defaults, for the operator
    // to keep or change. Once anything has been asked of the guard
    // (sending_configured), zero is shown as zero. The switch always opens
    // as sending is, so on a new guard it opens off.
    const neverAuthorized = status?.sending_configured === false
    const whole = (v: unknown, min: number, max: number) =>
      typeof v === 'number' && Number.isInteger(v) && v >= min && v <= max
        ? v
        : undefined
    const sats = (v: unknown, max: number) =>
      typeof v === 'number'
        ? whole(Math.floor(v / 1000), minCapSat, max)
        : undefined
    const inForce = {
      enabled:
        typeof status?.sending_enabled === 'boolean'
          ? status.sending_enabled
          : undefined,
      maxPaymentSat: neverAuthorized
        ? undefined
        : sats(status?.max_payment_msat, maxPaymentSat),
      max24hSat: neverAuthorized
        ? undefined
        : sats(status?.max_24h_msat, max24hSat),
      maxPaymentsInFlight: whole(
        status?.max_payments_in_flight,
        inFlight.min,
        inFlight.max,
      ),
      payWaitSeconds: whole(
        status?.pay_wait_seconds,
        waitSeconds.min,
        waitSeconds.max,
      ),
    }
    // Only what is known: a figure left out keeps the form's default.
    return Object.fromEntries(
      Object.entries(inForce).filter(([, v]) => v !== undefined),
    )
  },
  async ({ input }) => {
    const maxPaymentMsat = Math.round(input.maxPaymentSat) * 1000
    const max24hMsat = Math.round(input.max24hSat) * 1000
    if (maxPaymentMsat > max24hMsat) {
      throw new Error(
        i18n('The per-payment maximum must not exceed the 24-hour maximum.'),
      )
    }
    const now = new Date()
    const authorization = {
      id: randomBytes(8).toString('hex'),
      created_at: now.toISOString(),
      expires_at: new Date(now.getTime() + 10 * 60 * 1000).toISOString(),
      enabled: input.enabled,
      max_payment_msat: maxPaymentMsat,
      max_24h_msat: max24hMsat,
      // Left out when empty: the guard then uses its defaults.
      ...(input.maxPaymentsInFlight != null && {
        max_payments_in_flight: Math.round(input.maxPaymentsInFlight),
      }),
      ...(input.payWaitSeconds != null && {
        pay_wait_seconds: Math.round(input.payWaitSeconds),
      }),
    }
    const file = sdk.volumes.main.subpath('./guard/authorization.json')
    await mkdir(dirname(file), { recursive: true })
    await writeFile(file, JSON.stringify(authorization, null, 2) + '\n')
    return {
      version: '1',
      title: input.enabled
        ? i18n('Sending authorized')
        : i18n('Sending disabled'),
      message: input.enabled
        ? i18n(
            'The guard applies this within a few seconds. The Admin UI dashboard shows the caps in force.',
          )
        : i18n(
            'The guard applies this within a few seconds and starts no more payments. Payments already in flight run to their end.',
          ),
      result: null,
    }
  },
)
