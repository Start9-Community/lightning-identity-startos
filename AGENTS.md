# AGENTS.md

This is a StartOS service-package repository — it builds a `.s9pk` for StartOS.

Develop it inside a StartOS packaging workspace created by `start-cli s9pk init-workspace`,
which provides the packaging guide and agent context one level up. If you're reading this in a
bare clone with no workspace, the full guide is at <https://docs.start9.com/packaging>.

`service/` holds the application itself (Go); there is no separate upstream. `docs/design.md` is the rationale, updated when a decision changes.

## This repo

- The three-process split is the product. Never mount `credentials/`, `guard/` or any LND
  volume into `edge`; never mount LND's `main` volume anywhere (its `store.json` holds the
  wallet password and cipher seed) — the guard mounts the `admin` tier of LND's `public`
  volume and nothing else of LND's; never give `core` the admin macaroon. If a feature seems
  to need one of these, it needs a new socket request type instead, and that request type
  gets size bounds and a test in `internal/e2e`.
- `edge` ↔ `core` speaks exactly the request types in `internal/core/edgeipc.go`. Adding
  one is a security review, not a refactor.
- The uids in `startos/utils.ts`, the users in `Dockerfile` and `assets/prepare-volume.sh`
  must agree. Sockets are world-connectable on purpose; the uid check on accept is the auth.
  Each lives in a folder only its server's uid can write (`run/guard/`, `run/core/`) and is
  mounted only where it is dialled; never make one writable by another uid, or that process
  can bind the path first and impersonate the server to its clients.
- The guard bakes under two LND root keys of its own (`guard.ReceiveRootKeyID`,
  `guard.SpendRootKeyID`), never key 0, deletes both before its first bake and the spend key
  whenever sending goes off. Do not bake anything under key 0 or add a bake that skips the
  deletion: revoking this service's credentials must never require LND's Revoke Macaroons.
- The fake LND in `internal/e2e` answers a refused macaroon as LND does (HTTP 500, code 2,
  LND's wording). Keep it that way; `lnd.IsPermissionDenied` goes by that wording because
  LND gives it nothing else.
- `go build` in the sandbox uses `-modfile=.sandbox/go.mod`; the real `go.mod` carries no
  replaces but the two for `third_party/`. Run `go mod tidy` on a machine with module access
  before a release.
- `service/third_party/` holds copies of khatru and go-nostr, which `go.mod` uses in place of
  the releases. Each file is the released one except for the changes its README lists; never
  edit a copy without listing the change there, with the test that fails without it.
- `service/internal/admin/static/icon.svg` is a copy of the root `icon.svg` (the Admin UI
  embeds it; `go:embed` cannot reach above the module). Change the root icon, then copy it
  over; `TestIcon` fails while they differ.
- `internal/site` turns an uploaded zip into public files. Every rule there has a test that
  fails when the rule is removed; keep it that way, and never let an archive be written
  under `sites/` itself. A site is one domain's (`sites/<domain>/`); the domain is checked
  to be a DNS name in Go (`site.DomainDir`) before it is a path segment, whatever the
  package code already checked.
- An identity is on exactly one domain, and its address (`name@domain`) is its key
  everywhere: the store's name index, edge's lookups and limiter, both edge→core request
  types, log lines. Never look an identity up by name alone, and never build a URL or an
  address for an identity from anything but its own domain: use `Identity.Address()`,
  `Entry.BaseURL`, `Service.RelayOn(id.Domain)`. No domain is primary and none is a
  default: `NewIdentity` takes the domain, and the Admin UI asks for it. The stored
  `primaryUrl` and `LEGACY_DOMAIN` exist only to place identities and a site from before
  this; do not give them a second use. `docs/design.md` § 16 has the rules and the reasons.
- A record a request loaded when it began is stale by the time it ends. Never write one
  back whole: change a stored record in one transaction that reads it first
  (`store.TouchConnection`, `store.RevokeConnection`, `store.UpdateInvoice`). A
  connection's revocation is never undone, and `store.PutConnection` enforces it.
- An amount is a number from outside: an app's, an invoice's, a payer's. Bound it before it
  is added to anything (`core.MaxLedgerMsat`, an identity's limits), and add amounts that
  decide whether a payment may be made with `amount.Add` and `amount.Sub`, which stop at
  the ends of int64. A sum that wraps turns "far too much" into "less than nothing".
- A payment hash is public. One of this service's own invoices is settled in the ledger
  only when the invoice submitted is the invoice issued, never one that shares its hash.
- The guard tracks a payment by its invoice's payment hash, and lets through only the
  `SendPaymentV2` fields core sends (`sendFields` in `guard/middleware.go`). A field core
  starts to send is added there only after checking that it cannot make LND file the
  payment under another id, or take time of the caller's choosing before LND writes its
  record. A reservation is settled only by its own `SendPaymentV2` stream naming its
  payment hash, or by asking LND about that hash; never by a request id alone, which LND
  reuses after a restart. LND asked about a payment it has not yet written down says "not
  found": the guard does not act on that for a reservation it has only just carried over.
- A peer allowed on a socket is not trusted: it may be the process the socket contains.
  Nothing it does with connections may stop the server's process (`ipc.Server` bounds
  their number, closes idle ones, and never returns on a failed accept).
- The caps hold while the guard is registered as LND's middleware. Nothing a caller sends
  may end the guard's stream with LND (it receives a message of any size), and when the
  stream does end the guard registers again without waiting (`retryDelay`; a short wait
  only after a registration that ended within seconds, or an attempt that failed).
- Everything the internet can send core goes through `internal/e2e`; keep that test green
  and extend it with every protocol change.
