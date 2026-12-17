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
- The guard bakes under an LND root key of its own (`guard.ReceiveRootKeyID`), never key 0,
  and deletes it before its first bake. It also deletes `guard.RetiredSpendRootKeyID` at
  every start: versions before 0.2.0:0 baked a spend credential under it, and nothing is
  baked under it again. Do not bake anything under key 0 or add a bake that skips the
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
- A shared volume holds files this service did not write. It is mounted into `edge` only,
  always `readonly: true`, and only while a served domain's site is on it
  (`startos/sharedSites.ts`); never into `core` or `guard`, and never read by package code.
  Edge serves every site, uploaded or shared, through an `os.Root`
  (`internal/site/serve.go`): do not go back to `http.Dir` or join a request path onto a
  folder, and reach a shared site's folder through the volume's root, not by joining
  strings. A shared site never falls back to the uploaded folder. The tests in
  `internal/site/serve_test.go` and `TestSiteOnASharedVolume` fail when one of these is
  undone; keep it that way.
- A problem with a shared volume (revoked, offline, a refused mount, a bad folder) is a
  health-check message, never a failed start: `mountSharedSites` catches what
  `tryMountSharedVolume` throws.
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
  is added to anything (`core.MaxLedgerMsat`, an identity's limits). A sum that wraps turns
  "far too much" into "less than nothing", and one that stops at the ends of int64 at
  every step can still misstate a total that fits. Sum stored rows whole with
  `amount.Total` and bring the result to int64 once; compare with a limit by subtracting
  on the side that cannot wrap (`core.withinConnectionLimits`: spent > budget - cost).
- An operator's debit may take an identity's balance below zero; that is allowed, and the
  Admin UI shows it. `get_balance` never sends a negative number: it sends 0. Client
  libraries read the field as unsigned and fail on a minus sign.
- A payment hash is public. One of this service's own invoices is settled in the ledger
  only when the invoice submitted is the invoice issued, never one that shares its hash.
- The guard makes every payment (`guard/pay.go`); core holds no credential LND will pay on
  and has no code that sends one. Never give core such a credential, and never register an
  RPC middleware to check payments instead: a process that does not control LND's request
  path cannot rely on the order of checks inside it (`docs/design.md` § 18). The guard builds the `SendPaymentV2` request
  itself; nothing of the caller's goes into it but the invoice, the fee limit, and an
  amount for an invoice that names none. A field added to that request is added only after
  checking that it cannot make LND file the payment under another id than the invoice's
  payment hash (AMP does, and is refused).
- A reservation is written to disk before the call is made and is settled only by the
  guard's own stream or by LND's record of that payment hash. No message from core and no
  timer settles, releases or replaces one, and neither does an error on the guard's call,
  whatever its status code. LND asked about a payment it has not yet written down shows
  nothing of it: that is believed only when one guard process has seen it twice,
  `LookupAfter` apart (`absentTwiceLocked`). Even then a reservation is given back only
  if LND had answered the guard's call with an error. Where the guard heard nothing,
  LND may have made the payment and its record been deleted: the amount stays counted
  and the payment is `unresolved`, for the operator.
- LND keeps one record per payment hash, and it is not always the guard's payment. Never
  decide whose it is by comparing a clock with LND's. Automatic reconciliation and
  Release Payment use `payment.recordRelation` to identify the attempt a record belongs
  to. One of the two looks at a hash at a time (`claimAttemptLookup`), a release decides
  only on what is under the hash when it decides, and `reservePayment` refuses a second
  payment under a hash whatever became of the claim. A payment the guard makes carries
  the mark of the record that was there before it asked (`payment.before`); a record with
  that mark is not its own and any other is. Only a payment taken over from a version
  before 0.2.0:0, which has no mark, goes by the record's creation time, and where that
  does not fit the guard says nothing and leaves it to the operator.
- What an earlier version left in `state.json` is taken over once, at the first start
  (`State.Layout`). A ledger entry is a spend; never follow one again at a later start.
- `payment` answers only for payments the guard made, from the guard's own record, never
  by asking LND on core's behalf.
- Giving a reservation up, raising a cap, enabling sending and changing the two limits are
  the operator's, through files only the guard and the package runtime can reach
  (`guard/authorization.json`, `guard/release.json`). Nothing core can send does any of
  them. A release goes by LND's record, never by the request alone, and never by one
  reading of a record that has not ended: the payment must be old enough, and the guard
  must have watched the record stand unchanged (`quietForLocked`). A payment taken over from a
  version before 0.2.0:0 is not released at all while its record has not ended. A released payment stays in
  the guard's books, holding nothing, until LND's record ends, and is booked if LND pays it.
- The guard says "unknown" for a payment it never made and for one it has forgotten, and
  says with it where its record begins (`record_since`). Core treats "unknown" as "never
  made" only of a payment begun after that. Anything that makes the guard forget must
  move that time.
- The guard gives out a preimage only for a payment it held. An operator-vouched outcome
  can answer `payment`, never `pay`. Core books no more than the row asked for.
- An answer on a socket may be larger than a request (`ipc.MaxResponse`, `ipc.MaxFrame`),
  because the server is the side whose word is taken. A message too large to send must
  fail by itself and never close the connection: other calls, payments among them, are
  waiting on it. Keep the guard's status bounded (`guard.MaxListed`).
- A peer allowed on a socket is not trusted: it may be the process the socket contains.
  Nothing it does with connections may stop the server's process (`ipc.Server` bounds
  their number, closes idle ones, and never returns on a failed accept).
- Everything the internet can send core goes through `internal/e2e`; keep that test green
  and extend it with every protocol change.
