import { randomBytes } from 'node:crypto'
import { mkdir, writeFile } from 'node:fs/promises'
import { dirname } from 'node:path'
import { i18n } from '../i18n'
import { sdk } from '../sdk'

const { InputSpec, Value } = sdk

/**
 * Settles a payment the guard cannot settle by itself: one LND will never
 * finish (its record says "in flight" with no HTLC behind it), or one core
 * holds as pending from before the guard's own record of payments begins.
 *
 * It is an action here, not a button in the Admin UI, for the reason raising
 * a cap is: giving a reservation up lets more be spent, and saying how a
 * payment ended moves an identity's balance, so nothing reachable over HTTP
 * may do either. Like an authorization, the request is a file in `guard/` on
 * the main volume, which only the guard subcontainer mounts.
 *
 * The guard decides by LND's record of the payment, not by this request: it
 * books a payment that succeeded, and refuses to release one that has an
 * HTLC out. What it did is on the System page of the Admin UI.
 */
export const releasePayment = sdk.Action.withInput(
  'release-payment',
  async () => ({
    name: i18n('Release Payment'),
    description: i18n(
      "Settle a payment your node will never finish, or a pending payment the guard cannot answer for. The guard reads your node's record of the payment: if it succeeded it is booked as sent, if it failed its amount is given back, and if it has not ended it is released only when no HTLC is out, it is old enough, and the guard has watched it for ten minutes without your node sending anything. The first answer may be a time to ask again. The System page of the Admin UI lists the payments this applies to and shows the result.",
    ),
    warning: i18n(
      "A payment released while your node's record says it has not ended is put down as failed: its amount goes back to the identity and no longer counts against the 24-hour maximum. The guard goes on watching it. If your node pays it after all, the guard counts it against the 24-hour maximum then, but the identity keeps the amount it was given back.",
    ),
    allowedStatuses: 'only-running',
    group: null,
    visibility: 'enabled',
  }),
  InputSpec.of({
    paymentHash: Value.text({
      name: i18n('Payment hash'),
      description: i18n(
        'The 64-character payment hash, as the System page of the Admin UI shows it.',
      ),
      required: true,
      default: null,
      masked: false,
      placeholder: null,
      minLength: 64,
      maxLength: 64,
      patterns: [
        {
          regex: '^[0-9a-fA-F]{64}$',
          description: i18n('A payment hash is 64 hexadecimal characters.'),
        },
      ],
      warning: null,
    }),
  }),
  async () => null,
  async ({ input }) => {
    const now = new Date()
    const request = {
      id: randomBytes(8).toString('hex'),
      created_at: now.toISOString(),
      expires_at: new Date(now.getTime() + 10 * 60 * 1000).toISOString(),
      payment_hash: input.paymentHash.trim().toLowerCase(),
    }
    const file = sdk.volumes.main.subpath('./guard/release.json')
    await mkdir(dirname(file), { recursive: true })
    await writeFile(file, JSON.stringify(request, null, 2) + '\n')
    return {
      version: '1',
      title: i18n('Request written'),
      message: i18n(
        "The guard looks at your node's record of the payment within a few seconds. The System page of the Admin UI shows what it did.",
      ),
      result: null,
    }
  },
)
