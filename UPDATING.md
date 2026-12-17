# Updating Lightning Identity

There is no upstream: `service/` in this repository is the application and
`startos/` is the package. A release bumps both together.

## Releasing a change

1. In `service/`: `go test ./...` (the `internal/e2e` test runs guard, core and
   edge against a fake LND; it is the gate), then `go mod tidy` so `go.sum`
   matches `go.mod`. Commit `go.sum` — the Dockerfile tolerates a missing one
   for a first build, but a release must not depend on that.
2. Bump `version` and write `releaseNotes` in `startos/versions/current.ts`
   (`<app semver>:<package rev>`). The notes follow the packaging guide's
   Versions page, in every locale: what the update asks of the operator
   first, then a bold header per category, as long as the content needs.
   A package-only change bumps the rev; a service change bumps the semver
   and the rev resets to 0. Keep the
   rollback boundary at `v0.1.1_0.ts`: versions below it cannot read
   the multi-domain data.
   The guard's `state.json` is read by every later version and migrated in
   `guard.loadState` at start, not by the package: 0.2.0:0 takes over what
   earlier versions wrote there (`docs/design.md` § 18), once, and marks
   the file with its `layout`. A later change to what the file means takes
   a new layout number and a takeover that runs only below it. A version below
   0.2.0:0 does not know what 0.2.0:0 writes (payments in flight are under
   another key), so do not downgrade across it with a payment in flight.
   A downgrade across it also leaves sending off: 0.2.0:0 drops the nonce
   of the spend credential from `state.json`, the earlier guard needs it,
   and only a new authorization writes one. The operator has to run
   Authorize Sending again, and that version's form
   opens on its own defaults, not on the caps that were in force (seen on a
   node, 2026-12-12). The release notes say so.
3. Add a migration only when on-disk data changes: `core.db` is bbolt with
   JSON values and tolerates added fields; a renamed bucket or a changed
   `edge.json` shape needs one. The package's own code cannot open
   `core.db`, so such a migration lives in the service, runs at start and
   has to be safe to run every time: 0.1.1 re-keys identities by address
   and moves `site/` that way (`docs/design.md` § 16.6), with an empty
   `up` in `current.ts`.
4. `make` (needs Docker, `start-cli` and a packaging workspace), install, and
   walk `instructions.md` § Getting set up once more before publishing.

## Dependency pins

- `@start9labs/start-sdk` and `lnd-startos` in `package.json`. The LND host
  id and REST port are imported from `lnd-startos/startos/interfaces`; a
  change there is a change here.
- After an SDK bump, run `npm install` again until `package-lock.json`
  stops changing, and check that no older copy of the SDK is left in it.
  `lnd-startos` follows a branch, so the lockfile's commit for it (and for
  the packages it depends on in turn) has to move to one written for the
  same SDK, or `tsc` fails inside `node_modules`.
- LND is reached at `startos.internal:<port>`, which is what
  `sdk.host.getBridgeAddress` returns since SDK 5.0. REST is answered by the
  OS proxy and gRPC by LND's own certificate; both are checked against the
  StartOS root CA, so both certificates have to name `startos.internal`.
  After a change to the SDK or to the LND floor, confirm on a node that the
  Credentials health check passes, an invoice is made, and a payment is sent.
- `startos/domains.ts` takes only what StartOS marks as a public domain
  (`docs/design.md` § 16.1). `startos.internal` and any private domain the
  operator adds to the Public interface must never show under Public
  domains, in the health check or in the Admin UI.
- The Go toolchain in the `Dockerfile` (`golang:1.24-alpine`). Sites are
  served through `os.Root`, which needs Go 1.24 or later and is what keeps a
  link on a shared volume from leading out of a site's folder.
- Go modules in `service/go.mod`. `go-nostr` and `khatru` are built from
  the copies in `service/third_party/` (its README says how to check and
  update them); both are in maintenance mode, and their successor,
  `fiatjaf.com/nostr`, is not a replacement yet (`docs/design.md` § 17.4).
  Read their changelogs for hook-signature changes before bumping, and rerun
  the e2e test, under `-race` too.
- The Alpine base and the Go toolchain in `Dockerfile`. `google.golang.org/grpc`
  is pinned to the newest release that builds with that toolchain (1.80.x for
  Go 1.24); bump both together.
- The vendored LND protos in `service/proto/lnrpc` (see its README): replace
  from the LND tag you support and run `make proto` in `service/`.
