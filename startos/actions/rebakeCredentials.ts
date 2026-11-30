import { i18n } from '../i18n'
import { sdk } from '../sdk'

/**
 * Restarts the service. A guard that starts deletes the two LND root keys its
 * credentials are baked under and bakes new ones, so this both renews and
 * revokes: every credential the service held before is dead at LND, and
 * nothing else on the node is touched (LND's own Revoke Macaroons regenerates
 * admin.macaroon for every service). Use after that action, after restoring a
 * backup onto another node, or when a credential may have been copied.
 */
export const rebakeCredentials = sdk.Action.withoutInput(
  'rebake-credentials',
  async () => ({
    name: i18n('Rebake Credentials'),
    description: i18n(
      "Restart the service so the guard replaces its LND credentials at once. Every credential it issued before stops working; LND's own macaroons and other services are not affected. Use after revoking macaroons in LND, after restoring onto a different node, or if a credential may have been copied.",
    ),
    warning: i18n(
      'The service restarts; addresses are unreachable for a few seconds.',
    ),
    allowedStatuses: 'only-running',
    group: null,
    visibility: 'enabled',
  }),
  async ({ effects }) => {
    await sdk.restart(effects)
    return {
      version: '1',
      title: i18n('Restarting'),
      message: i18n('The guard bakes a new credential as soon as LND answers.'),
      result: null,
    }
  },
)
