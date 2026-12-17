import { randomBytes } from 'node:crypto'
import { T } from '@start9labs/start-sdk'
import { i18n } from '../i18n'
import { sdk } from '../sdk'
import {
  folderPath,
  readSharedSites,
  SharedSite,
  writeSharedSites,
} from '../sharedSites'
import {
  archiveFile,
  archivePath,
  discardArchive,
  hasUploadedSite,
  maxArchiveBytes,
  prepareFolders,
  runSiteTool,
  siteDomains,
} from '../site'

const { InputSpec, Value, Variants } = sdk

/** What `edge site install` reports (service/internal/site.Report). */
type InstallReport = {
  files: number
  bytes: number
  wrapper: string
  skipped_hidden: number
  skipped_special: number
  removed: number
  kept: boolean
}

const labels = () => ({
  default: i18n('Default page'),
  upload: i18n('Uploaded files'),
  shared: i18n('Shared volume'),
})

/** What one domain shows now, and how the domain select says it. */
type Showing = {
  domain: string
  source: 'default' | 'upload' | 'shared'
  text: string
  site?: SharedSite
}

/** What each of these domains shows now. */
async function showing(
  domains: string[],
  shared: SharedSite[],
  grants: T.GrantedSharedVolume[],
): Promise<Showing[]> {
  const label = labels()
  return Promise.all(
    domains.map(async (domain): Promise<Showing> => {
      const site = shared.find((s) => s.domain === domain)
      if (site) {
        const name =
          grants.find((g) => g.id === site.volume)?.name ??
          `(${i18n('a volume no longer shared')}, ${site.volume})`
        const folder = [name, site.path].filter(Boolean).join('/')
        return {
          domain,
          source: 'shared',
          text: `${label.shared}: ${folder}`,
          site,
        }
      }
      return (await hasUploadedSite(domain))
        ? { domain, source: 'upload', text: label.upload }
        : { domain, source: 'default', text: label.default }
    }),
  )
}

const megabytes = (bytes: number) =>
  bytes < 1024 * 1024
    ? `${Math.max(1, Math.round(bytes / 1024))} KB`
    : `${(bytes / (1024 * 1024)).toFixed(1)} MB`

/**
 * The one place a domain's site is chosen. A domain shows one of three
 * things at its root, and the form names them:
 *
 * - the default page: no site. Choosing it deletes the files uploaded for
 *   the domain and lets go of a folder on a shared volume.
 * - uploaded files: one zip archive, which StartOS receives into `upload/`
 *   (which nothing serves) and the unpacker — strict about paths, links,
 *   hidden files and size; see service/internal/site — turns into the
 *   domain's site in a throwaway container. Without an archive, the files
 *   uploaded before are served again.
 * - a folder on a shared volume (sharedSites.ts). Nothing is copied: the
 *   choice is stored, and the uploaded files stay where they are, unserved.
 *
 * Edge notices uploaded files on the next request, so an upload onto an
 * uploaded site restarts nothing. A change to or from a shared volume is a
 * change of setting, which restarts the service: that is when `main` mounts.
 *
 * A form's fields cannot follow the domain chosen in it, so what each
 * domain shows now is said in the domain select itself, beside its name.
 * The select is built when the form opens, so that is always current.
 */
export const configureSites = sdk.Action.withInput(
  'configure-sites',
  async () => ({
    name: i18n('Configure Sites'),
    description: i18n(
      'Choose what each of your public domains shows at its root: the plain default page, a static website you upload as a .zip archive, or a folder on a StartOS shared volume. Lightning Address, NIP-05 and relay endpoints keep working alongside any of them.',
    ),
    warning: i18n(
      'Choosing "Default page" deletes the files uploaded for that domain. Changing to or from a shared volume restarts the service.',
    ),
    allowedStatuses: 'any',
    group: null,
    visibility: 'enabled',
  }),
  InputSpec.of({
    domain: Value.dynamicSelect(async ({ effects }) => {
      const { domains } = await siteDomains(effects)
      const shared = await readSharedSites()
      const grants =
        shared.length > 0 ? await sdk.getSharedVolumes(effects).once() : []
      const now = await showing(domains, shared, grants)
      return {
        name: i18n('Domain'),
        description: i18n(
          'The domain to configure, with what it shows now. Each domain of the Public interface has its own site. A domain that has left the interface is listed while it still has one, so that it can be set to "Default page".',
        ),
        values: Object.fromEntries(
          now.map((n) => [n.domain, `${n.domain} (${n.text})`]),
        ),
        // Nothing is preselected unless there is nothing to choose.
        default: domains.length === 1 ? domains[0] : null,
        disabled:
          domains.length > 0
            ? false
            : i18n('Add a public domain to the Public interface first.'),
      }
    }),
    site: Value.dynamicUnion(async ({ effects }) => {
      const { domains } = await siteDomains(effects)
      const shared = await readSharedSites()
      const grants = await sdk.getSharedVolumes(effects).once()
      // A site keeps a volume it can no longer reach as its selection, so
      // that the form still opens; a new choice has to be a granted one.
      const revoked = [
        ...new Set(
          shared
            .map((s) => s.volume)
            .filter((id) => !grants.some((g) => g.id === id)),
        ),
      ]
      // StartOS maps select labels back to ids; labels must be unique.
      const volumes: Record<string, string> = Object.fromEntries([
        ...grants.map((g) => [g.id, g.name]),
        ...revoked.map((id) => [
          id,
          `(${i18n('a volume no longer shared')}, ${id})`,
        ]),
      ])
      const label = labels()
      // With one domain the form opens on what that domain has.
      const now = await showing(domains, shared, grants)
      const only = now.length === 1 ? now[0] : null

      return {
        name: i18n('Site'),
        description: i18n('What the domain shows at its root.'),
        default: only?.source ?? null,
        disabled: Object.keys(volumes).length > 0 ? false : ['shared'],
        variants: Variants.of({
          default: {
            name: label.default,
            spec: InputSpec.of({}),
          },
          upload: {
            name: label.upload,
            spec: InputSpec.of({
              archive: Value.dynamicFile(async ({ effects }) => {
                await prepareFolders()
                return {
                  name: i18n('Site archive (.zip)'),
                  description: i18n(
                    'One .zip archive with an index.html at its top level (a single folder wrapped around everything is fine). At most 50 MB, 200 MB unpacked and 2,000 files. Hidden files (names starting with a dot, such as .git or .env) are left out, except a top-level .well-known folder. Leave empty to serve the files already uploaded for this domain.',
                  ),
                  extensions: ['.zip'],
                  required: false,
                  uploadId: await sdk.prepareUpload(effects, {
                    volume: 'main',
                    path: archivePath(randomBytes(8).toString('hex')),
                    maxSize: maxArchiveBytes,
                    mode: 0o600,
                    uid: 0,
                    gid: 0,
                  }),
                }
              }),
              keep: Value.toggle({
                name: i18n('Keep existing files'),
                description: i18n(
                  'Off: the archive becomes the whole site and the files there now are deleted. On: the archive is added to the current site, replacing files with the same path and removing nothing.',
                ),
                default: false,
                warning: null,
              }),
            }),
          },
          shared: {
            name:
              grants.length > 0
                ? label.shared
                : i18n(
                    'Shared volume (give Lightning Identity access to one first, under Shared Volumes in StartOS)',
                  ),
            spec: InputSpec.of({
              volume: Value.dynamicSelect(() => ({
                name: label.shared,
                description: i18n(
                  'The shared volume that holds the site. Read-only access is enough, and the volume is never changed. The part of this service that faces the internet can read the whole volume, though it serves only the folder, so prefer a volume that holds nothing private.',
                ),
                values: volumes,
                default:
                  only?.site?.volume ??
                  (grants.length === 1 ? grants[0].id : null),
                disabled: revoked,
              })),
              folder: Value.text({
                name: i18n('Folder'),
                description: i18n(
                  'The folder on the volume that holds the site, as a path from the top of the volume, with an index.html at its top. Leave empty if the volume itself is the site. The folder is read where it is, so what you put there is what visitors see; hidden files are not served.',
                ),
                required: false,
                default: only?.site?.path || null,
                placeholder: 'websites/example',
              }),
            }),
          },
        }),
      }
    }),
  }),
  async () => null,
  async ({ effects, input }) => {
    const { domain, site } = input
    // Checked again here: the selects were built when the form opened.
    const { domains, served } = await siteDomains(effects)
    if (!domains.includes(domain))
      throw new Error(
        i18n('${domain} is not a domain of the Public interface.', { domain }),
      )
    const shared = await readSharedSites()
    const was = shared.find((s) => s.domain === domain)
    const others = shared.filter((s) => s.domain !== domain)
    const notServed = () =>
      new Error(
        i18n('${domain} is not a domain of the Public interface.', { domain }),
      )
    const letGo = i18n(
      'The folder on the shared volume is no longer served for this domain, and nothing on the volume was changed; the service restarts to apply that.',
    )

    if (site.selection === 'default') {
      const { removed } = await runSiteTool<{ removed: number }>(effects, [
        'remove',
        '-sites',
        '/sites',
        '-domain',
        domain,
      ])
      if (was) await writeSharedSites(effects, others)
      const notes: string[] = []
      if (was) notes.push(letGo)
      if (removed > 0)
        notes.push(i18n('${removed} uploaded files were deleted.', { removed }))
      notes.push(
        was || removed > 0
          ? i18n('${domain} shows the default page.', { domain })
          : i18n('${domain} was already showing the default page.', {
              domain,
            }),
      )
      return {
        version: '1',
        title:
          was || removed > 0
            ? i18n('Site removed')
            : i18n('There was no site to remove'),
        message: notes.join(' '),
        result: null,
      }
    }

    if (site.selection === 'upload') {
      const { archive, keep } = site.value
      const name = archive && archiveFile(archive.path)
      const notes: string[] = []
      try {
        if (!served.includes(domain)) throw notServed()
        if (archive && !name) throw new Error(i18n('No archive was uploaded.'))
        if (name) {
          await prepareFolders()
          const report = await runSiteTool<InstallReport>(effects, [
            'install',
            '-archive',
            `/upload/${name}`,
            '-sites',
            '/sites',
            '-domain',
            domain,
            '-max-archive',
            String(maxArchiveBytes),
            ...(keep ? ['-keep'] : []),
          ])
          notes.push(
            i18n(
              '${files} files (${size}) are now served at the root of ${domain}.',
              {
                files: report.files,
                size: megabytes(report.bytes),
                domain,
              },
            ),
          )
          if (report.kept) {
            notes.push(i18n('The files already there were kept.'))
          } else if (report.removed > 0) {
            notes.push(
              i18n('The ${removed} files of the previous site were deleted.', {
                removed: report.removed,
              }),
            )
          }
          if (report.wrapper) {
            notes.push(
              i18n(
                'The folder "${folder}" that wrapped everything in the archive was removed from the paths.',
                { folder: report.wrapper },
              ),
            )
          }
          if (report.skipped_hidden > 0) {
            notes.push(
              i18n('${count} hidden or system files were left out.', {
                count: report.skipped_hidden,
              }),
            )
          }
          if (report.skipped_special > 0) {
            notes.push(
              i18n('${count} links or special files were left out.', {
                count: report.skipped_special,
              }),
            )
          }
        } else if (!(await hasUploadedSite(domain))) {
          throw new Error(
            i18n(
              'Choose a .zip archive: no site has been uploaded for ${domain} yet.',
              { domain },
            ),
          )
        } else {
          notes.push(
            i18n('${domain} serves the files uploaded before.', { domain }),
          )
        }
      } finally {
        if (name) await discardArchive(name)
      }
      // The uploaded files are the site now.
      if (was) {
        await writeSharedSites(effects, others)
        notes.push(letGo)
      }
      return {
        version: '1',
        title: name ? i18n('Site installed') : i18n('Site set'),
        message: notes.join(' '),
        result: null,
      }
    }

    if (!served.includes(domain)) throw notServed()
    const { volume } = site.value
    const grant = (await sdk.getSharedVolumes(effects).once()).find(
      (g) => g.id === volume,
    )
    // Only the domain's own setting may keep a volume that is not granted.
    if (!grant && was?.volume !== volume)
      throw new Error(
        i18n(
          'Choose a shared volume Lightning Identity has access to. Give it access under Shared Volumes in StartOS.',
        ),
      )
    const path = folderPath(site.value.folder)
    await writeSharedSites(effects, [...others, { domain, volume, path }])
    const notes = [
      i18n(
        'After the restart, ${domain} serves ${folder}. The "Sites on shared volumes" health check says whether it is being served, or what is missing.',
        {
          domain,
          folder: [grant?.name ?? volume, path].filter(Boolean).join('/'),
        },
      ),
    ]
    if (await hasUploadedSite(domain))
      notes.push(
        i18n(
          'The files uploaded for this domain are kept and no longer served.',
        ),
      )
    return {
      version: '1',
      title: i18n('Site set'),
      message: notes.join(' '),
      result: null,
    }
  },
)
