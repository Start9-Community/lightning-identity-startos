import { FileHelper, z } from '@start9labs/start-sdk'
import { sdk } from '../sdk'

const shape = z.looseObject({
  /**
   * Legacy, read and never written: the URL the Set Primary Domain action
   * stored (https://<domain>) while the service had one domain. It says
   * which domain identities and the site from that time belong to, which
   * is used once, at the first start of a release with per-identity domains.
   */
  primaryUrl: z.string().optional().catch(undefined),
  /** scrypt hash of the admin password; the password itself is never stored. */
  adminPasswordHash: z.string().optional().catch(undefined),
  /**
   * The domains whose site is a folder on a shared volume and not an
   * uploaded one: the volume's id, which outlives a rename, and the folder
   * inside it ('' for the volume itself). A list, so that a write replaces
   * it whole. See startos/sharedSites.ts.
   */
  sharedSites: z
    .array(
      z.object({ domain: z.string(), volume: z.string(), path: z.string() }),
    )
    .optional()
    .catch(undefined),
})

/**
 * Package-owned state on the mountless `startos` volume. Nothing inside the
 * container can read this file; `main` reads it and hands the processes the
 * derived values (an env var with the hash, the base URL).
 */
export const storeJson = FileHelper.json(
  { base: sdk.volumes.startos, subpath: './store.json' },
  shape,
)
