import { T } from '@start9labs/start-sdk'
import { sdk } from './sdk'
import { publicHostId, publicInterfaceId } from './utils'

/**
 * Every domain of the Public interface is served, and each identity lives on
 * exactly one of them: alice@a.example and alice@b.example are two
 * identities. No domain is primary: the operator chooses one for each new
 * identity in the Admin UI. See docs/design.md § 16.
 */

/** One domain the Public interface answers at, and the URL it is served at. */
export type PublicDomain = { domain: string; url: string }

/**
 * A lowercase DNS name, as the Go side accepts it (identity.ValidDomain).
 * A domain becomes a folder name under `sites/`, so nothing else gets through.
 */
const domainName =
  /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$/
export const isDomainName = (s: string) =>
  s.length > 0 && s.length <= 253 && domainName.test(s)

/**
 * The domains of the Public interface, sorted by name: the domain names the
 * operator added to it as public domains, served over TLS. Only those work,
 * because a wallet on the other side of the world has to fetch the address
 * over HTTPS; Tor and .local names cannot be resolved by the wallets paying,
 * and neither can a private domain, which is a name for the LAN or a VPN.
 *
 * StartOS calls both sorts "domain", so the sort is checked here and not
 * left to the filter. From StartOS 0.4.3 the OS also lists `startos.internal`
 * on every interface, as a private domain: it is the name other services on
 * the server reach this one by, over the bridge. The SDK this package is
 * built with does not yet count it as a bridge address, so `nonLocal` lets
 * it through. It is nobody's public domain. Re-check this when the SDK
 * moves to 5.0, whose `nonLocal` drops that name itself (UPDATING.md).
 *
 * `.const()` on this restarts the service when a domain is added or
 * removed, which is how core learns of it.
 */
export const publicDomains = (effects: T.Effects) =>
  sdk.host.getOwn(effects, publicHostId, (host): PublicDomain[] => {
    const binding =
      host &&
      Object.values(host.bindings).find(
        (b) => publicInterfaceId in b.interfaces,
      )
    if (!binding) return []
    const address = binding.interfaces[publicInterfaceId].addressInfo.nonLocal
    const urls = new Map<string, string>()
    for (const h of address
      .filter({ kind: 'domain' })
      .format('hostname-info')) {
      if (!h.ssl || h.metadata.kind !== 'public-domain') continue
      const domain = h.hostname.toLowerCase()
      if (isDomainName(domain) && !urls.has(domain))
        urls.set(domain, address.toUrl(h))
    }
    return [...urls]
      .map(([domain, url]) => ({ domain, url }))
      .sort((a, b) => (a.domain < b.domain ? -1 : a.domain > b.domain ? 1 : 0))
  })

/** The host part of a URL, lowercase, or '' if it is not one. */
export function hostOf(url: string | null | undefined): string {
  if (!url) return ''
  try {
    return new URL(url).hostname.toLowerCase()
  } catch {
    return ''
  }
}
