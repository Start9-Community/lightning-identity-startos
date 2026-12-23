import { sdk } from './sdk'

/**
 * `main` carries core's database and master key (so a restore brings every
 * identity and NWC pairing back), the relay's event store and the guard's
 * state, and the static sites (`sites/<domain>/`) if there are any. `credentials/` and `run/` are
 * regenerated at start and left out, as is `upload/`, which only ever holds
 * a site archive on its way to being unpacked.
 * `startos` carries the admin password hash, and the URL an installation
 * from before per-identity domains chose as its one domain (read once more
 * after a restore, to put those identities and that site where they were).
 */
export const { createBackup, restoreInit } = sdk.setupBackups(async () =>
  sdk.Backups.ofVolumes('main', 'startos').setOptions({
    // Anchored: a site's own files can have these names.
    exclude: [
      '/credentials/**',
      '/run/**',
      '/upload/**',
      '/guard/*.tmp',
      '/identities/*.tmp',
    ],
  }),
)
