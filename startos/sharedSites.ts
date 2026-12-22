import { SubContainer, T } from '@start9labs/start-sdk'
import { storeJson } from './fileModels/store.json'
import { i18n } from './i18n'
import { manifest } from './manifest'
import { sdk } from './sdk'

/**
 * A domain's site can be a folder on a StartOS shared volume instead of an
 * uploaded archive: storage the operator owns and grants to this service,
 * and fills from wherever they like. The choice is stored per domain, by
 * the volume's id. `main` mounts each volume a served domain uses into
 * edge's container and nowhere else, always read-only whatever the grant
 * allows, and tells edge which folder is which domain's. Edge opens every
 * file relative to the selected site's folder (service/internal/site/serve.go).
 * Published paths never follow symbolic links.
 */
export type SharedSite = { domain: string; volume: string; path: string }

/** Where StartOS packages mount a granted volume, by its name. */
const sharedRoot = '/mnt/volumes'
/** What edge is told for a volume that is no longer granted: never mounted. */
const noVolume = (id: string) => `/mnt/no-volume/${id}`

export const readSharedSites = async (): Promise<SharedSite[]> =>
  (await storeJson.read((s) => s.sharedSites).once()) ?? []

export const writeSharedSites = (effects: T.Effects, sites: SharedSite[]) =>
  storeJson.merge(effects, { sharedSites: sites })

/**
 * The folder as it is stored and as edge accepts it: slash-separated, no
 * slash at either end, '' for the volume itself. A `..` or `.` segment is
 * refused here and again by edge.
 */
export function folderPath(input: string | null | undefined): string {
  const segments = (input ?? '')
    .trim()
    .split('/')
    .filter((s) => s !== '')
  if (
    segments.some((s) => s === '.' || s === '..' || s.includes('\0')) ||
    segments.join('/').length > 1024
  )
    throw new Error(
      i18n(
        'Enter the folder as a path from the top of the volume, such as websites/example.',
      ),
    )
  return segments.join('/')
}

/** Whether a stored folder is in the form `folderPath` gives. */
export function isFolderPath(path: string): boolean {
  try {
    return folderPath(path) === path
  } catch {
    return false
  }
}

/** A volume name that can be one folder name under /mnt/volumes. */
const mountable = (name: string) =>
  name !== '' &&
  name !== '.' &&
  name !== '..' &&
  !/[/\0]/.test(name) &&
  Buffer.byteLength(name) <= 255

export type SiteMount = SharedSite & {
  /** The volume's name, or null when it is no longer granted. */
  name: string | null
  mountpoint: string
  problem: 'revoked' | 'unavailable' | 'failed' | null
}

/**
 * Where each of these sites' volumes will be mounted in edge's container.
 * The grants are read with `.const()` only when a site uses one: a grant
 * given or taken, a rename, or a volume coming or going then re-runs
 * `main`, which is where mounts are made.
 */
export async function planSharedSites(
  effects: T.Effects,
  sites: SharedSite[],
): Promise<SiteMount[]> {
  if (sites.length === 0) return []
  const grants = await sdk.getSharedVolumes(effects).const()
  return sites.map((site) => {
    const grant = grants.find((g) => g.id === site.volume)
    if (!grant)
      return {
        ...site,
        name: null,
        mountpoint: noVolume(site.volume),
        problem: 'revoked',
      }
    if (!mountable(grant.name)) {
      console.error(
        `shared volume ${grant.id}: its name cannot be a mount path`,
      )
      return {
        ...site,
        name: grant.name,
        mountpoint: noVolume(site.volume),
        problem: 'failed',
      }
    }
    return {
      ...site,
      name: grant.name,
      mountpoint: `${sharedRoot}/${grant.name}`,
      problem: null,
    }
  })
}

/**
 * Mounts the planned volumes into edge's container, each once, read-only
 * whatever the grant allows, and writes down on the plan what did not
 * mount. A volume that is offline, or a mount StartOS refuses, is for the
 * health check to report and stops nothing. Run after the volume layout is
 * prepared: this is what first creates edge's container, whose own mounts
 * need their folders.
 */
export async function mountSharedSites(
  edge: Pick<SubContainer<typeof manifest>, 'tryMountSharedVolume'>,
  plan: SiteMount[],
): Promise<void> {
  const outcomes = new Map<string, SiteMount['problem']>()
  for (const site of plan) {
    if (site.problem) continue
    if (!outcomes.has(site.volume)) {
      let problem: SiteMount['problem'] = null
      try {
        const outcome = await edge.tryMountSharedVolume({
          id: site.volume,
          mountpoint: site.mountpoint,
          readonly: true,
        })
        if (outcome.kind !== 'mounted') problem = 'unavailable'
      } catch (e) {
        console.error(`shared volume ${site.volume} (${site.name}):`, e)
        problem = 'failed'
      }
      outcomes.set(site.volume, problem)
    }
    site.problem = outcomes.get(site.volume)!
  }
}

/** Edge's SHARED_SITES: domain to mount path and folder. */
export const sharedSitesEnv = (mounts: SiteMount[]) =>
  JSON.stringify(
    Object.fromEntries(
      mounts.map((m) => [m.domain, { volume: m.mountpoint, path: m.path }]),
    ),
  )

/**
 * What the "Sites on shared volumes" health check says: for each site,
 * that it is served, or the one thing that keeps it from being served. The
 * look at the folder is edge's own (`edge site probe`), run in edge's
 * container as edge's user, so it finds what a request would find.
 */
export async function sharedSitesHealth(
  edge: SubContainer<typeof manifest>,
  mounts: SiteMount[],
): Promise<{ result: 'success' | 'failure'; message: string }> {
  const serving: string[] = []
  const problems: string[] = []
  for (const m of mounts) {
    const { domain, path } = m
    const name = m.name ?? ''
    const folder = path ? `${name}/${path}` : name
    let state: string = m.problem ?? ''
    if (!state) {
      const res = await edge.exec(
        [
          '/usr/local/bin/edge',
          'site',
          'probe',
          '-volume',
          m.mountpoint,
          '-path',
          path,
        ],
        { user: 'edge' },
      )
      try {
        state = String(JSON.parse(String(res.stdout)).state)
      } catch {
        state = 'failed'
      }
    }
    switch (state) {
      case 'serving':
        serving.push(
          i18n('${domain} is served from ${folder}.', { domain, folder }),
        )
        break
      case 'revoked':
        problems.push(
          i18n(
            '${domain}: Lightning Identity no longer has access to the shared volume this site is on. Give it access again under Shared Volumes in StartOS, or choose another site for the domain in Configure Sites.',
            { domain },
          ),
        )
        break
      case 'unavailable':
      case 'no-volume':
        problems.push(
          i18n(
            '${domain}: the shared volume ${name} is not available. The site is served again once it is.',
            { domain, name },
          ),
        )
        break
      case 'no-folder':
        problems.push(
          i18n(
            '${domain}: the shared volume ${name} has no folder "${path}". Create it, or correct the folder in Configure Sites.',
            { domain, name, path },
          ),
        )
        break
      case 'not-folder':
        problems.push(
          i18n(
            '${domain}: "${path}" on the shared volume ${name} is a file, not a folder.',
            { domain, name, path },
          ),
        )
        break
      case 'no-index':
        problems.push(
          i18n(
            '${domain}: ${folder} has no index.html, so the default page is shown. Put the site there, with index.html at the top.',
            { domain, folder },
          ),
        )
        break
      case 'unreadable':
        problems.push(
          i18n(
            '${domain}: Lightning Identity is not allowed to read ${folder} or its index.html. Make the folder and its files readable by everyone.',
            { domain, folder },
          ),
        )
        break
      case 'refused':
        problems.push(
          i18n(
            '${domain}: could not open ${folder} or its index.html. Use a folder on the selected volume and a regular index.html, not a symbolic link.',
            { domain, folder },
          ),
        )
        break
      default:
        problems.push(
          i18n(
            '${domain}: the shared volume ${name} could not be mounted. The service log says why.',
            { domain, name },
          ),
        )
    }
  }
  return {
    result: problems.length > 0 ? 'failure' : 'success',
    message: [...problems, ...serving].join(' '),
  }
}
