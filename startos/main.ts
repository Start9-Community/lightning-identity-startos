import { manifest as lndManifest } from 'lnd-startos/startos/manifest'
import {
  controlHostId as lndControlHostId,
  gRPCHostId as lndGrpcHostId,
  gRPCPort as lndGrpcPort,
  restPort as lndRestPort,
} from 'lnd-startos/startos/interfaces'
import { credentialsHealth } from './credentials'
import { hostOf, publicDomains } from './domains'
import { storeJson } from './fileModels/store.json'
import { i18n } from './i18n'
import { sdk } from './sdk'
import {
  isFolderPath,
  mountSharedSites,
  planSharedSites,
  sharedSitesEnv,
  sharedSitesHealth,
} from './sharedSites'
import { adminPort, paths, publicPort, uids } from './utils'

const imageId = 'lightning-identity'

/**
 * Three subcontainers from one image, each seeing only its slice of the
 * `main` volume and running as its own uid. The topology is the security
 * model; see README.md § Processes and trust boundaries.
 */
export const main = sdk.setupMain(async ({ effects }) => {
  console.info(i18n('Starting Lightning Identity!'))

  // ---- inputs that restart the service when they change ----
  // Every domain of the Public interface is served; an identity lives on
  // one of them. Adding or removing a domain restarts the service.
  const domains = await publicDomains(effects).const()
  // The one domain of an installation from before that, whether or not it
  // is still on the interface: where its identities and its site belong.
  // Nothing writes this any more, so it never changes.
  const legacyDomain = hostOf(
    await storeJson.read((s) => s.primaryUrl).const(effects),
  )
  const adminPasswordHash = await storeJson
    .read((s) => s.adminPasswordHash)
    .const(effects)
  // The domains whose site is a folder on a shared volume. One that has
  // left the interface keeps its setting and gets no mount. A folder not
  // in the form the action stores is not passed on: edge refuses to start
  // on one.
  const sharedSites = (
    (await storeJson.read((s) => s.sharedSites).const(effects)) ?? []
  ).filter(
    (s) => domains.some((d) => d.domain === s.domain) && isFolderPath(s.path),
  )

  // LND's REST port over the bridge (startos.internal:<port>, the name
  // StartOS gives the bridge). Null until LND has unlocked and bound it; the
  // env var is then omitted and the processes wait.
  const lndRest = await sdk.host
    .getBridgeAddress(effects, {
      packageId: 'lnd',
      hostId: lndControlHostId,
      internalPort: lndRestPort,
    })
    .const()
  // LND's gRPC, TLS passthrough, for the guard only: it makes payments
  // over it. LND answers with its own certificate here, which names
  // startos.internal.
  const lndGrpc = await sdk.host
    .getBridgeAddress(effects, {
      packageId: 'lnd',
      hostId: lndGrpcHostId,
      internalPort: lndGrpcPort,
    })
    .const()
  const lndEnv = {
    ...(lndRest && { LND_REST_URL: `https://${lndRest}` }),
  }
  const guardLndEnv = {
    ...lndEnv,
    ...(lndGrpc && { LND_GRPC_ADDRESS: lndGrpc }),
  }

  // The StartOS root CA signs LND's certificate; the two processes that dial
  // LND pin it. It travels as an env var so it never lands on a volume.
  const rootCa = await sdk.getRootCa(effects)

  // ---- mounts ----
  const vol = (subpath: string, mountpoint: string, readonly: boolean) =>
    ({ volume: sdk.volumes.main, subpath, mountpoint, readonly }) as const

  const edgeSub = sdk.SubContainer.of(
    effects,
    { imageId },
    sdk.Mounts.of()
      .mountVolume(vol('edge', '/edge', false))
      .mountVolume(vol('identities', '/identities', true))
      .mountVolume(vol('run/core', paths.coreRunDir, false))
      .mountVolume(vol('sites', '/sites', true)),
    'edge',
  )
  // Where the volumes those sites are on will be mounted: in edge alone.
  const siteMounts = await planSharedSites(effects, sharedSites)
  const coreSub = sdk.SubContainer.of(
    effects,
    { imageId },
    sdk.Mounts.of()
      .mountVolume(vol('core', '/core', false))
      .mountVolume(vol('identities', '/identities', false))
      .mountVolume(vol('run', paths.runDir, false))
      .mountVolume(vol('credentials', '/credentials', true)),
    'core',
  )
  const guardSub = sdk.SubContainer.of(
    effects,
    { imageId },
    sdk.Mounts.of()
      .mountVolume(vol('credentials', '/credentials', false))
      .mountVolume(vol('guard', '/guard', false))
      .mountVolume(vol('run/guard', paths.guardRunDir, false))
      // LND's `public` volume, `admin` tier: admin.macaroon and a copy of
      // tls.cert, and nothing else. LND's `main` volume — store.json (wallet
      // password + cipher seed), tls.key, wallet.db — is not mounted
      // anywhere in this package. LND rewrites the tier on each start once
      // its wallet is unlocked.
      .mountDependency<typeof lndManifest>({
        dependencyId: 'lnd',
        volumeId: 'public',
        subpath: 'admin',
        mountpoint: '/lnd/admin',
        readonly: true,
      }),
    'guard',
  )

  // One root-run oneshot owns the layout: StartOS mounts volumes root-owned,
  // and each process must own exactly its slice. Each socket's folder is
  // writable by its server alone; the sockets themselves check the peer uid.
  const prepareSub = sdk.SubContainer.of(
    effects,
    { imageId },
    sdk.Mounts.of().mountVolume({
      volume: sdk.volumes.main,
      subpath: null,
      mountpoint: '/data',
      readonly: false,
    }),
    'prepare',
  )

  return (
    sdk.Daemons.of(effects)
      .addOneshot('prepare', {
        subcontainer: prepareSub,
        exec: {
          command: ['/usr/local/bin/prepare-volume.sh', '/data'],
          user: 'root',
          env: {
            EDGE_UID: String(uids.edge),
            CORE_UID: String(uids.core),
            GUARD_UID: String(uids.guard),
            // Where a site from before sites were per domain belongs.
            ...(legacyDomain && { LEGACY_DOMAIN: legacyDomain }),
          },
        },
        requires: [],
      })
      // Starts as root for one read: LND exports admin.macaroon owned by
      // root and not world-readable, on a read-only mount, so no uid we
      // choose can open it. The guard reads it into memory and
      // drops to `guard` before it creates a file, a socket or a connection;
      // see cmd/guard/main.go. If LND rotates macaroons the guard exits and is
      // restarted here, which reads the new file.
      .addDaemon('guard', {
        subcontainer: guardSub,
        exec: {
          command: ['/usr/local/bin/guard'],
          user: 'root',
          env: {
            ...guardLndEnv,
            GUARD_RUN_AS: 'guard',
            LND_CA_PEM: rootCa,
            LND_ADMIN_MACAROON: '/lnd/admin/admin.macaroon',
            CREDENTIALS_DIR: '/credentials',
            GUARD_DIR: '/guard',
            GUARD_SOCKET: paths.guardSocket,
            GUARD_ALLOWED_UIDS: String(uids.core),
            // No GUARD_IPRANGE: LND's REST sits behind the OS's addSsl proxy,
            // so LND sees the proxy as the client for every REST call and an
            // IP caveat distinguishes nothing (found on the box 2026-10-21;
            // design §5.1). It would only bite on gRPC, which core does not
            // use yet.
          },
        },
        ready: {
          display: i18n('Credentials'),
          // Whether the receive credential is baked, and whether sending
          // is off or on: see credentials.ts.
          fn: () => credentialsHealth(),
          gracePeriod: 60_000,
        },
        requires: ['prepare'],
      })
      .addDaemon('core', {
        subcontainer: coreSub,
        exec: {
          command: ['/usr/local/bin/core'],
          user: 'core',
          env: {
            ...lndEnv,
            LND_CA_PEM: rootCa,
            CORE_DATA: '/core',
            CREDENTIALS_DIR: '/credentials',
            IDENTITIES_DIR: '/identities',
            GUARD_SOCKET: paths.guardSocket,
            EDGE_SOCKET: paths.edgeSocket,
            EDGE_UIDS: String(uids.edge),
            ADMIN_LISTEN: `:${adminPort}`,
            LOCAL_RELAY_URL: `ws://127.0.0.1:${publicPort}/relay`,
            ...(domains.length > 0 && {
              DOMAINS: domains.map((d) => d.url).join(','),
            }),
            ...(legacyDomain && { LEGACY_DOMAIN: legacyDomain }),
            ...(adminPasswordHash && {
              ADMIN_PASSWORD_HASH: adminPasswordHash,
            }),
          },
        },
        ready: {
          display: i18n('Admin UI'),
          fn: () =>
            sdk.healthCheck.checkPortListening(effects, adminPort, {
              successMessage: i18n('The Admin UI is ready'),
              errorMessage: i18n('The Admin UI is not ready'),
            }),
        },
        // Not `guard`: the Admin UI must come up to configure identities even
        // while LND is still locked and no credential exists yet.
        requires: ['prepare'],
      })
      // Mounts the shared volumes that sites are on into edge's container,
      // read-only, before edge starts; nothing to do while there are none.
      // After `prepare`: it is what first creates that container, whose own
      // mounts need their folders.
      .addOneshot('site-volumes', {
        subcontainer: edgeSub,
        exec: {
          fn: async (sub) => {
            await mountSharedSites(sub, siteMounts)
            return null
          },
        },
        requires: ['prepare'],
      })
      .addDaemon('edge', {
        subcontainer: edgeSub,
        exec: {
          command: ['/usr/local/bin/edge'],
          user: 'edge',
          env: {
            EDGE_LISTEN: `:${publicPort}`,
            EDGE_DATA: '/edge',
            IDENTITIES_DIR: '/identities',
            CORE_SOCKET: paths.edgeSocket,
            SITES_DIR: '/sites',
            ...(siteMounts.length > 0 && {
              SHARED_SITES: sharedSitesEnv(siteMounts),
            }),
          },
        },
        ready: {
          display: i18n('Public endpoints'),
          fn: () =>
            sdk.healthCheck.checkPortListening(effects, publicPort, {
              successMessage: i18n(
                'Lightning Address, NIP-05 and relay endpoints are serving',
              ),
              errorMessage: i18n('The public endpoints are not serving'),
            }),
        },
        requires: ['core', 'site-volumes'],
      })
      // Not a daemon: what the operator has to do next when there is no
      // domain yet. The service runs without one (the Admin UI has to, to
      // be set up), but no address resolves and no identity can be added,
      // and this is the place in StartOS that says so. The list is read
      // above with `.const()`, so the answer here is always current.
      .addHealthCheck('domains', {
        ready: {
          display: i18n('Public domains'),
          fn: () =>
            domains.length > 0
              ? {
                  result: 'success',
                  message: domains.map((d) => d.domain).join(', '),
                }
              : {
                  result: 'loading',
                  waiting: true,
                  message: i18n(
                    'Add a public domain to the Public interface. Until then no Lightning Address, NIP-05 name or wallet connection can resolve.',
                  ),
                },
        },
        requires: [],
      })
      // Only while a site is on a shared volume: what is served from where,
      // or what keeps a site from being served.
      .addHealthCheck('shared-sites', () =>
        siteMounts.length === 0
          ? null
          : {
              ready: {
                display: i18n('Sites on shared volumes'),
                // The folder is the operator's to fill at any time, so this
                // looks again, but not on every tick: each look runs a
                // command in edge's container.
                trigger: sdk.trigger.cooldownTrigger(30_000),
                fn: () => sharedSitesHealth(edgeSub, siteMounts),
              },
              requires: ['edge'],
            },
      )
  )
})
