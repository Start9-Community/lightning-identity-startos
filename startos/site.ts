import { lstat, mkdir, readdir, rm, stat } from 'node:fs/promises'
import { join } from 'node:path'
import { T } from '@start9labs/start-sdk'
import { isDomainName, publicDomains } from './domains'
import { sdk } from './sdk'
import { readSharedSites } from './sharedSites'

/**
 * The optional static sites, one per domain, are chosen in one action,
 * Configure Sites. An uploaded site is `sites/<domain>/` on the main
 * volume; edge mounts `sites/` read-only and serves each domain's folder at
 * that domain's `/`. Neither daemon takes part in an upload: StartOS
 * receives the archive, and `edge site ...` — the unpacker in
 * service/internal/site — runs once in a throwaway container that mounts
 * the upload and sites folders and nothing else. A domain's site can
 * instead be a folder on a shared volume (sharedSites.ts), which takes the
 * uploaded one's place for as long as it is set.
 */

/** Largest archive StartOS will accept for the upload, in bytes. */
export const maxArchiveBytes = 50 * 1024 * 1024

/**
 * Where an archive lands. Not under `sites/`: everything there is served to
 * the internet, and an archive would be downloadable until it was unpacked.
 * Nothing mounts this folder except the one-off that unpacks.
 */
const uploadSubpath = 'upload'
const sitesSubpath = 'sites'
const uploadDir = () => sdk.volumes.main.subpath(`./${uploadSubpath}`)
const sitesDir = () => sdk.volumes.main.subpath(`./${sitesSubpath}`)

/** An upload is `upload/site-<16 hex>.zip`; anything else is not ours. */
const archiveName = /(?:^|\/)upload\/(site-[0-9a-f]{16}\.zip)$/

/** A volume-relative destination for one upload form. */
export const archivePath = (id: string) => `${uploadSubpath}/site-${id}.zip`

/** The archive's file name, from the destination StartOS reports back. */
export function archiveFile(volumePath: string): string | null {
  return archiveName.exec(volumePath)?.[1] ?? null
}

/**
 * Makes the two folders (StartOS needs the upload's parent to exist, and a
 * mount needs its subpath) and deletes archives nobody came back for. A
 * prepared upload lives 30 minutes and a transfer at most an hour, so
 * anything older than two hours is abandoned.
 */
export async function prepareFolders(): Promise<void> {
  await mkdir(uploadDir(), { recursive: true, mode: 0o700 })
  await mkdir(sitesDir(), { recursive: true, mode: 0o755 })
  const cutoff = Date.now() - 2 * 60 * 60 * 1000
  for (const name of await readdir(uploadDir())) {
    const file = join(uploadDir(), name)
    const st = await stat(file).catch(() => null)
    if (st && st.mtimeMs < cutoff)
      await rm(file, { recursive: true, force: true })
  }
}

/** Deletes one uploaded archive, whether or not it was used. */
export async function discardArchive(name: string): Promise<void> {
  await rm(join(uploadDir(), name), { force: true })
}

/**
 * Runs `edge site <args>` as a one-off and returns what it printed. On
 * failure the error is the one sentence the tool wrote to say what was
 * wrong, which is meant for the operator.
 */
export async function runSiteTool<Report>(
  effects: T.Effects,
  args: string[],
): Promise<Report> {
  const mounts = sdk.Mounts.of()
    .mountVolume({
      volume: sdk.volumes.main,
      subpath: uploadSubpath,
      mountpoint: '/upload',
      readonly: true,
    })
    .mountVolume({
      volume: sdk.volumes.main,
      subpath: sitesSubpath,
      mountpoint: '/sites',
      readonly: false,
    })
  const res = await sdk.SubContainer.withTemp(
    effects,
    { imageId: 'lightning-identity' },
    mounts,
    'site-tool',
    (sub) =>
      sub.exec(['/usr/local/bin/edge', 'site', ...args], { user: 'root' }),
  )
  if (res.exitCode !== 0) {
    const said = String(res.stderr).trim().split('\n').pop()
    throw new Error(said || `edge site ${args[0]} failed`)
  }
  return JSON.parse(String(res.stdout)) as Report
}

/**
 * The domains that have a site folder or a folder on a shared volume, and
 * the served ones, sorted: a domain that has left the interface is listed
 * for as long as either remains, so that its site can still be removed.
 */
async function domainsWithSites(
  served: string[],
  shared: { domain: string }[],
): Promise<string[]> {
  const domains = new Set(served)
  const entries = await readdir(sitesDir(), { withFileTypes: true }).catch(
    () => [],
  )
  for (const entry of entries)
    if (entry.isDirectory() && isDomainName(entry.name)) domains.add(entry.name)
  for (const { domain } of shared) if (isDomainName(domain)) domains.add(domain)
  return [...domains].sort()
}

/**
 * What Configure Sites offers in its domain select: the domains of the
 * Public interface (`served`), and with them any other that still has a
 * site.
 */
export async function siteDomains(
  effects: T.Effects,
): Promise<{ domains: string[]; served: string[] }> {
  const served = (await publicDomains(effects).once()).map((d) => d.domain)
  return {
    domains: await domainsWithSites(served, await readSharedSites()),
    served,
  }
}

/** Whether a domain has an uploaded site: an index.html in its folder. */
export async function hasUploadedSite(domain: string): Promise<boolean> {
  if (!isDomainName(domain)) return false
  const st = await lstat(join(sitesDir(), domain, 'index.html')).catch(
    () => null,
  )
  return !!st && st.isFile()
}
