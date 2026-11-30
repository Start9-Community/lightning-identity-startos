import { i18n } from '../i18n'
import { sdk } from '../sdk'
import { runSiteTool, siteDomains } from '../site'

const { InputSpec, Value } = sdk

/**
 * Deletes one domain's site. Edge goes back to its plain default page for
 * that domain on the next request; nothing restarts.
 */
export const removeSite = sdk.Action.withInput(
  'remove-site',
  async () => ({
    name: i18n('Remove Site'),
    description: i18n(
      'Delete the static website served at the root of one of your public domains. That domain goes back to a plain default page; Lightning Address, NIP-05 and relay endpoints are unaffected.',
    ),
    warning: i18n(
      'Every file in the site folder is deleted. This cannot be undone; keep your own copy of the site.',
    ),
    allowedStatuses: 'any',
    group: i18n('Static Site'),
    visibility: 'enabled',
  }),
  InputSpec.of({
    domain: Value.dynamicSelect(async ({ effects }) => {
      const { domains, served } = await siteDomains(effects, true)
      return {
        name: i18n('Domain'),
        description: i18n(
          'The domain whose site to delete. A domain that has left the Public interface is listed for as long as its site folder remains.',
        ),
        values: Object.fromEntries(domains.map((d) => [d, d])),
        // Nothing is preselected unless there is nothing to choose.
        default: domains.length === 1 ? domains[0] : null,
        disabled:
          domains.length > 0
            ? false
            : served.length > 0
              ? i18n('There was no site to remove')
              : i18n('Add a public domain to the Public interface first.'),
      }
    }),
  }),
  async () => null,
  async ({ effects, input }) => {
    const domain = input.domain
    // Checked again here: the select was built when the form opened.
    if (!(await siteDomains(effects, true)).domains.includes(domain))
      throw new Error(
        i18n('${domain} is not a domain of the Public interface.', { domain }),
      )
    const { removed } = await runSiteTool<{ removed: number }>(effects, [
      'remove',
      '-sites',
      '/sites',
      '-domain',
      domain,
    ])
    return {
      version: '1',
      title:
        removed > 0
          ? i18n('Site removed')
          : i18n('There was no site to remove'),
      message:
        removed > 0
          ? i18n(
              '${removed} files were deleted. ${domain} shows the default page again.',
              { removed, domain },
            )
          : i18n('The site folder was already empty.'),
      result: null,
    }
  },
)
