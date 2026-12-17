<p align="center">
  <img src="icon.svg" alt="Lightning Identity" width="21%">
</p>

# Lightning Identity on StartOS

> Lightning Identity has no upstream outside this repository: `service/` is the
> application and `startos/` is the package, so this document describes the
> service as a whole. The protocols it speaks behave as their specifications say
> unless something below says otherwise — see the Documentation section of
> `instructions.md` for links.

Lightning Identity gives an LND node **Lightning Addresses**, **Nostr NIP-05 names** and **Nostr Wallet Connect**, for any number of identities, on one or more public domains.

- **Lightning Addresses:** `name@yourdomain` is payable from any Lightning wallet (LUD-16) and can be zapped from Nostr, with a signed zap receipt for every zap (NIP-57).
- **NIP-05 names:** The same `name@yourdomain` verifies a Nostr profile (NIP-05).
- **Nostr Wallet Connect:** Nostr apps connect to an identity (NIP-47) to make invoices, read the balance and history, be notified of payments, and pay invoices. Each connection has its own permissions, budget and expiry.
- **A wallet for each identity:** Every identity has its own balance and history.
- **Sending payments only when authorized:** Receiving works from the start. Sending is off until the operator authorizes it in StartOS, under per-payment and 24-hour caps enforced by a separate guard process, which is the only part of the service that can pay.
- **Nothing else to run:** Includes a specialized Nostr relay for wallet traffic and zap receipts.
- **Several domains:** Every public domain on the Public interface is served, and each identity lives on one of them, so `alice@a.example` and `alice@b.example` are two identities.
- **Static site option:** Serves a static website at the root of each public domain, uploaded as a zip archive through a StartOS action or read from a folder on a StartOS shared volume.

This is a native StartOS service: this repository is both the package and the upstream. It is designed around one rule: **the process that faces the internet holds no credentials, and the process that holds LND's admin macaroon listens on nothing.**

- **Repo:** <https://github.com/Start9-Community/lightning-identity-startos>
- **Design document:** `docs/design.md` (the trust model, the reasons for it, and what is deferred to later milestones)
- **Security policy:** `SECURITY.md` (how to report a vulnerability privately)

---

## Table of Contents

- [Image and Container Runtime](#image-and-container-runtime)
- [Volume and Data Layout](#volume-and-data-layout)
- [File Models](#file-models)
- [Dependencies](#dependencies)
- [Network Access and Interfaces](#network-access-and-interfaces)
- [Installation and First-Run Flow](#installation-and-first-run-flow)
- [Actions](#actions)
- [Tasks](#tasks)
- [Health Checks](#health-checks)
- [Backups and Restore](#backups-and-restore)
- [Limitations and Differences](#limitations-and-differences)
- [Quick Reference for AI Consumers](#quick-reference-for-ai-consumers)

---

## Image and Container Runtime

One image, built from `./Dockerfile`: three static Go binaries (`edge`, `core`, `guard`) from `service/` on Alpine, with three unprivileged users. The image has no entrypoint; each daemon names its binary. `guard` is launched as root and drops to its user itself after one read: LND exports `admin.macaroon` root-owned and not world-readable, on a read-only mount, so it can only be read before the drop (`cmd/guard/main.go`; `GUARD_RUN_AS=guard`). Nothing is created, opened or dialled before the drop, and the drop is verified irreversible.

| Property      | Value                                      |
| ------------- | ------------------------------------------ |
| Image         | `lightning-identity`, built from this repo |
| Architectures | x86_64, aarch64                            |
| Users         | `edge` 1001, `core` 1002, `guard` 1003     |

| Subcontainer | Runs                           | User    | Purpose                                                                         |
| ------------ | ------------------------------ | ------- | ------------------------------------------------------------------------------- |
| `prepare`    | `prepare-volume.sh` (oneshot)  | `root`  | Lays out and chowns the volume subpaths before every start; moves a site from before sites were per domain (`site/`) to `sites/<legacy domain>/` |
| `site-volumes` | package code (oneshot)       | —       | Mounts the shared volumes that sites are on into `edge`'s container, read-only, before `edge` starts; does nothing while there are none |
| `guard`      | `/usr/local/bin/guard`         | `guard` | Reads `admin.macaroon`; bakes and renews the receive credential; reads the node's channels for the dashboard's liquidity view; no TCP listener |
| `core`       | `/usr/local/bin/core`          | `core`  | Identities, invoices, zap receipts, NWC, Admin UI on 8081                        |
| `edge`       | `/usr/local/bin/edge`          | `edge`  | Public HTTP on 8080: LNURL, NIP-05, relay, optional static sites (uploaded, or on a shared volume mounted read-only) |
| `site-tool` (temporary) | `/usr/local/bin/edge site install\|remove` | `root` | Exists only while the Configure Sites action installs or deletes an uploaded site; mounts `upload/` and `sites/` and nothing else |

`attach` to `core` for application logs about invoices and NWC, to `guard` for credential problems, to `edge` for public traffic and the relay.

### Processes and trust boundaries

StartOS subcontainers share one network namespace and are isolated by mount namespace and uid. The package uses that: every process sees only its slice of the volume, and the three talk over unix sockets whose servers check the peer's uid (`SO_PEERCRED`), never over loopback TCP. Each socket sits in a folder only its server's uid can write, so no other process can take its path.

| Process | Can reach                                              | Holds                                                                 | Cannot see                                      |
| ------- | ------------------------------------------------------ | --------------------------------------------------------------------- | ----------------------------------------------- |
| `edge`  | the internet (inbound); `core` over `edge-core.sock`   | nothing secret: the identity document (read-only), relay events       | any credential, any key, the admin UI           |
| `core`  | LND REST over the bridge; `guard` over `guard.sock`; relays (outbound) | `recv.macaroon` (read-only), per-identity zap and NWC keys (sealed), the ledger (bbolt) | `admin.macaroon`, the guard's state directory   |
| `guard` | LND REST and gRPC over the bridge                      | `admin.macaroon` (read-only directory mount), the credential it bakes, the payments it is making | the public interface, core's data, edge's data |

The receive credential is URI-scoped (`GetInfo`, `AddInvoice`, `LookupInvoice`, `SubscribeInvoices`, `invoicesrpc.Invoices/CancelInvoice` for self-pay, `DecodePayReq` to read an invoice before asking the guard to pay it — no list or balance RPCs, and nothing that pays; histories and balances come from core's own per-identity ledger), carries a `time-before` caveat (24 h, renewed hourly) and is verified against LND before it is published. It is baked under an LND root key used for nothing else (`5507420089548628854`), not the node's default, so it can be revoked without regenerating LND's own macaroons: the guard deletes that key and bakes under a new one each time it starts, which ends every receive credential from an earlier run. There is deliberately no IP caveat: LND's REST on StartOS sits behind the OS's TLS proxy, so LND sees the proxy as the client of every REST call and an IP lock could not tell this service from a laptop on the LAN (the guard supports one via `GUARD_IPRANGE`, for a future gRPC client where it would mean something). A compromised `edge` can ask `core` for invoices and nothing else; a compromised `core` can create invoices, read its own ledger, and ask the guard to pay, which the guard does only within its caps. It holds no credential LND will pay on.

**Sending** exists only after the Configure Sending action, and `core` never holds a credential that can pay. It asks the guard over `guard.sock` (`pay`: an invoice, a fee limit, and an amount only for an invoice that names none), and the guard pays with the admin macaroon it already holds, over gRPC. For each request the guard decodes the invoice itself, refuses an AMP or expired invoice, checks the total (amount plus fee limit) against the per-payment cap and against what is spent and reserved in the rolling 24 hours, writes a reservation under the payment hash, and only then calls `SendPaymentV2`, with nothing of the caller's in the request but the invoice, the fee limit and that amount. It settles the reservation from its own call: success books what LND reports, failure gives it back. When the call ends without a verdict (an error of any kind, a lost connection, a restart of either side) the reservation stays and the guard asks LND for its record of the hash once a minute until the record says how the payment ended. Before it reserves, the guard notes LND's record of the hash as it stands (and refuses if that is a payment in flight or made), so that afterwards it can tell its own payment's record from an earlier one without comparing clocks. When LND has twice, a minute apart, shown nothing of the payment, the reservation is given back if LND had answered the guard's call with an error (it refused). If the guard heard nothing (its call broke, or it was restarted), it cannot tell a payment that never reached LND from one whose record was deleted, so what it held stays counted as spent for a day and the payment is listed as unresolved for the operator. There is no timer after which a payment is assumed spent or assumed failed. `core` learns how a payment ended by asking the guard (`payment`), which answers only for payments it made, from a record it keeps for 30 days (at most 2,048 payments) and says the beginning of with every "unknown". At most 32 payments are in flight at once and a caller waits 75 seconds before it is told "in flight"; both can be changed with the caps. A guard that is stopped means nothing is paid. Until 0.2.0:0 `core` held a spend credential and the guard checked each payment as an RPC middleware inside LND; `docs/design.md` § 18 says why that changed. The LND root key that credential was under (`5507420089566129764`) is deleted at every start, so a copy from an earlier version is dead. A credential LND stops accepting before it expires (its root key deleted by hand, or regenerated by Revoke Macaroons) is replaced without waiting for the renewal: `core` tells the guard when LND refuses one, and the guard asks LND itself before baking another. Core's per-connection budgets are a soft layer under the guard's caps; the e2e test proves a core that ignores its budget is still capped.

TLS to LND pins the StartOS root CA: `main` reads it with `sdk.getRootCa` on every start and hands it to `core` and `guard` as `LND_CA_PEM`, so it never lands on a volume; `core` also adds that root to the system roots (Alpine's `ca-certificates-bundle`) it verifies Nostr relays against, so a relay with a StartOS-issued certificate — this service's own public URL, another package's — works like a public one, though `core` never dials its own relay by its public name (loopback instead); LND's certificate is issued by that CA and names `startos.internal`, the name LND is reached by over the bridge.

## Volume and Data Layout

Two volumes. `main` is split into subpaths, each mounted only where needed; `startos` is never mounted.

| Subpath (`main`) | Mounted in                                   | Owner   | Purpose                                                          |
| ---------------- | -------------------------------------------- | ------- | ---------------------------------------------------------------- |
| `edge/`          | edge rw `/edge`                              | `edge`  | relay event store (`relay.db`)                                   |
| `core/`          | core rw `/core`                              | `core`  | `core.db` (bbolt), `master.key` (0600)                           |
| `identities/`    | core rw, edge ro `/identities`               | `core`  | `edge.json`, the public identity document core writes for edge   |
| `credentials/`   | guard rw, core ro `/credentials`             | `guard` | `recv.macaroon`, `status.json` |
| `guard/`         | guard rw `/guard`                            | `guard` | `state.json` (latch, caps, limits, 24 h ledger, payments in flight and how the others ended); `authorization.json` and `release.json` written by the package's actions and consumed by the guard |
| `run/guard/`     | guard rw, core rw `/run/lightning-identity/guard` | `guard` | `guard.sock`                                              |
| `run/core/`      | core rw, edge rw `/run/lightning-identity/core`   | `core`  | `edge-core.sock`                                          |
| `sites/`         | edge ro `/sites`                             | root    | optional static sites, one folder per domain: `sites/<domain>/` is served at that domain's `/` while it holds an `index.html`; written by the Configure Sites action |
| `upload/`        | no daemon; the Configure Sites one-off ro `/upload` | root, 0700 | a site archive between upload and unpacking; emptied of anything older than two hours at start |
| LND `public`, subpath `admin` | guard ro `/lnd/admin` | —  | `admin.macaroon` (and a copy of `tls.cert`) as LND exports it for dependents; LND's `main` volume (wallet seed, `tls.key`, `wallet.db`) is not mounted anywhere |

| a granted shared volume | edge ro `/mnt/volumes/<name>`, only while a served domain's site is on it | the operator | a domain's site as a folder on storage the operator owns; see Sites on shared volumes |

`startos` volume: `store.json` only (see File Models).

### Sites on shared volumes

The package declares `sharedVolumes: true`, so StartOS offers it under **System → Shared Volumes** and on the service's own **Shared Volumes** tab. It asks for nothing by itself. A granted volume does nothing until **Configure Sites** names a folder on it as one domain's site; the choice is kept in `store.json` by the volume's id, so a rename needs nothing changed.

- **Into `edge` and nowhere else, read-only.** `main` mounts each volume that a served domain's site is on at `/mnt/volumes/<name>`, the path other StartOS packages use, with `readonly: true` whatever access the grant gives. `core` and `guard` never see a shared volume. A volume no site uses is not mounted.
- **Edge serves the folder and nothing outside it.** Every site, uploaded or shared, is opened as an `os.Root` and each file through it (`service/internal/site/serve.go`), so no request path and no link in the folder reaches another file: not the rest of the volume, not `/identities`, not the relay's store. A shared site's folder is itself reached through the volume's root, so a link on the volume cannot make another part of the container the site. A link that stays inside the folder is an ordinary file. What cannot be opened answers 404.
- **The whole volume is readable by `edge`**, the process the internet reaches, though it serves only the folder. That is the cost of a mount, and why the action advises a volume that holds nothing private.
- **A shared site takes the uploaded site's place** on its domain for as long as it is set, also while the volume is away: the domain then shows the default page, never the upload from before. The uploaded files are kept: choosing "Uploaded files" for the domain in Configure Sites serves them again (with or without a new archive), and "Default page" deletes them.
- **The same rules as an uploaded site:** served only while the folder holds an `index.html` that is a file, checked on each request; no directory listings; GET and HEAD only; nothing hidden, except under a top-level `/.well-known/`. A change on the volume is visible on the next request.
- **Restarts.** Setting or removing a shared site restarts the service, because mounts are made when `main` runs. While a site is on a shared volume, so does a grant given or taken, a rename, and a volume becoming available or unavailable. A volume that cannot be mounted does not stop the service: the **Sites on shared volumes** health check names it. With no site on a shared volume the package does not watch the grants, and none of this restarts anything.

## File Models

| File         | Volume    | Format | Modeled             | Written by                                         |
| ------------ | --------- | ------ | -------------------- | -------------------------------------------------- |
| `store.json` | `startos` | JSON   | Yes, `FileHelper.json` | Set Admin Password (`adminPasswordHash`); Configure Sites (`sharedSites`). `primaryUrl` is legacy: read, never written (see Domains) |

`main.ts` reads both with `.const()`, and the list of the Public interface's domains the same way: changing the password, or adding or removing a domain, restarts the service. The password itself is never stored; the scrypt hash reaches `core` as `ADMIN_PASSWORD_HASH`.

Everything the application itself configures (identities, connections) lives in `core/core.db` and is edited only through the Admin UI; the package models none of it.

## Dependencies

| Dependency | Required | Kind      | Health checks | Mounted                                        | Why                                      |
| ---------- | -------- | --------- | ------------- | ---------------------------------------------- | ---------------------------------------- |
| LND        | Yes      | `running` | `lnd`         | the `admin` tier of its `public` volume only, read-only, into `guard` | Invoices, settlement, node info |

LND's REST address is resolved over the bridge (`sdk.host.getBridgeAddress`, host `control`, internal port 8080, which gives `startos.internal:<port>`) and injected as `LND_REST_URL`; its gRPC address (host `grpc`, port 10009, TLS passthrough) goes to the guard alone as `LND_GRPC_ADDRESS`, for the payments it makes. Until LND has unlocked and bound it, the variable is omitted, the guard logs that it is waiting, the Credentials check stays red, and `main` heals with one restart when the binding appears. The version floor is the first LND build that exports `admin.macaroon` on its `public` volume. The two other tiers are not used: `readonly` cannot bake or pay, and `payments` cannot bake the receive credential or delete its root key.

## Network Access and Interfaces

| Interface | Id       | Type  | Port | Served by | Description                                                                      |
| --------- | -------- | ----- | ---- | --------- | -------------------------------------------------------------------------------- |
| Public    | `public` | `api` | 8080 | edge      | `/.well-known/lnurlp/{name}`, `/lnurlp/{name}/callback`, `/lnurlp/{name}/verify/{hash}`, `/.well-known/nostr.json`, `/relay` (WebSocket + NIP-11), `/health`, optional static site at `/`. Which domain a request is for is read from its `Host` header |
| Admin UI  | `admin`  | `ui`  | 8081 | core      | Identity and NWC management, password-protected                                 |

Both are `protocol: 'http'` bindings: the OS terminates TLS and adds `X-Forwarded-For`/`-Proto`. **Only the Public interface should ever get a public domain**, and it may have several (see Domains below); the Admin UI is for LAN/Tor. The edge trusts only the rightmost `X-Forwarded-For` value.

Limits on the Public interface, all per client (an IPv4 address, or an IPv6 /64):

| Limit | Value | What happens |
| --- | --- | --- |
| Requests | 60 a minute, 60 at once (`EDGE_REQUESTS_PER_MINUTE`) | `429`, logged at most once a minute per client |
| Not-found answers (`404`/`405`) | more than 20 in a minute | the client is refused everything (`429` with `Retry-After`) for 10 minutes; logged once when the block starts and once when it ends, with the number of requests refused |
| Invoice requests per Lightning Address | 60 a minute (`EDGE_INVOICES_PER_MINUTE`) | LNURL error |

The not-found block is what stops a vulnerability scanner (`/.env`, `/.git/config`, …): a real wallet or browser almost never causes a 404. Only public addresses can be blocked — if the client address is a private one (a proxy in front that does not pass the real address on), every visitor shares it, so it is rate limited but never blocked. `core`'s own loopback connection to the relay is exempt from all three. The static site and the default page answer `GET` and `HEAD` only. `/health` returns `{"ok":true}` (200) or `{"ok":false}` (503) and nothing else, and asks `core` at most once every 10 seconds however often it is requested. The relay has its own per-client connection, event and subscription limits, which `core`'s loopback connection is exempt from as well, since every wallet reply and zap receipt comes from it.

Outbound: `core` connects to the embedded relay over loopback (`ws://127.0.0.1:8080/relay`) and to any relays an identity lists, to publish zap receipts, NWC responses and notifications and to subscribe to NWC requests.

## Installation and First-Run Flow

1. Install with LND installed and unlocked (order does not matter; the package heals).
2. One task appears: **Set Admin Password** (critical); it must be done before the service can start.
3. Add a public domain to the **Public** interface. Until there is one, the **Public domains** health check says so and nothing can resolve. More domains can be added at any time; the service restarts and serves each.
4. Open the Admin UI (LAN), sign in, add an identity and choose its domain (with one domain there is nothing to choose). Its address is `name@<domain>` at once; its NIP-05 is live if a Nostr pubkey was given.
5. For NWC, create a connection on the identity's page; the URI/QR is shown once.

No credential exists until LND is unlocked; the guard bakes it within seconds of LND's REST port appearing.

## Domains

Every domain on the Public interface that StartOS serves over TLS is a domain of this service. Nothing has to be configured per domain: add it to the interface, and after the restart that follows it is served.

- **No domain is primary.** There is no default and no action to choose one. (0.1.0 had a Set Primary Domain action; see Upgrading below.)
- **The Admin UI keeps domain names and their count off the sign-in page.** After signing in, the **System** page lists the domains.
- **An identity lives on one domain.** It is chosen when the identity is created: with several domains the form starts on none and a choice is required, with one it is that one. It is shown as part of its address everywhere in the Admin UI, whose list is grouped by domain, then name. The same name on another domain is another identity: its own keys, balance, history and connections.
- **Which domain a request is for** is read from its `Host` header, which the OS proxy passes on (`X-Forwarded-Host` is not consulted; the proxy strips client-supplied `X-Forwarded-*` headers). `/.well-known/lnurlp/{name}`, the callback, the verify endpoint and `/.well-known/nostr.json` answer only for the identities of that domain, and every URL in an answer names the identity's own domain. An invoice can be verified only as the address it was created for.
- **One relay under every name.** `wss://<domain>/relay` is the same relay for each domain. An identity's NWC connection strings name its own domain, so they keep working whatever other domains come and go. `core` reaches all of those names over loopback.
- **One site per domain,** in `sites/<domain>/` or a folder on a shared volume.
- **Disabling an identity** withdraws its address and stops new invoices; existing invoices remain verifiable on its domain.
- **An invoice is verified as the address it was issued for,** which is the address in its verify URL, whatever became of the identity since: disabled, or moved to another domain. The address is recorded on the invoice. Startup assigns legacy invoices their identity's address before the identity can be moved.
- **Moving an identity** to another served domain is an edit on its page. Its old address stops resolving for new payments, invoices already issued there still verify there, and apps already connected keep working while the old domain still points at this service.
- **A domain that is removed from the interface** takes nothing with it. Its identities stay on it and are marked "domain not served" in the Admin UI (and under Needs attention) until the domain is added back or they are moved; no connection string is issued for them meanwhile, and nothing is sent to the relay of a domain that is no longer this service's. Its site folder, or its setting for a folder on a shared volume, stays until the domain is set to "Default page" in Configure Sites; the volume is not mounted for a domain that is not served.
- **Upgrading from 0.1.0.** The URL its Set Primary Domain action stored stays in `store.json` and is read once more, for one purpose: at the first start, identities that have no domain are written down as being on it, and the site in `site/` is moved to `sites/<that domain>/`. This holds even if that domain is no longer on the interface; the identities are then on a domain that is not served, and the Admin UI says so. A task for the removed action is cleared at init. If the destination already has a site, the legacy folder stays unserved and `site.migrated` records the completed decision; removing the destination later cannot republish the legacy site.
- **Domains are a matter of naming, not of privacy.** Every identity is paid by the same Lightning node from the same address, so anyone who looks can tell that two domains are one operator.

## Actions

### Set Admin Password (`set-admin-password`)

- **When:** first run, and to rotate.
- **Changes:** `adminPasswordHash` in `store.json` (scrypt, N=16384 r=8 p=1).
- **Cost:** restarts the service (core reads the hash at start).
- **Repeat safety:** destructive on rerun — replaces the password and, since sessions live in `core`'s memory, signs everyone out of the Admin UI; the action warns once a hash exists.
- **Output:** the new password, masked and copyable, shown once.

### Configure Sending (`configure-sending`)

Named Authorize Sending, with the id `authorize-sending`, until 0.2.0:0.

- **When:** to enable NWC payments, to raise a cap, or to disable sending from StartOS (disabling and lowering are also one click in the Admin UI).
- **Input:** enabled (toggle), maximum per payment (sats), maximum per 24 hours (sats); the first must not exceed the second. Two optional limits of the guard's own: payments in flight at once (1 to 128, default 32) and how long a wallet waits for a payment before it is told the payment is still in flight (5 to 300 seconds, default 75). The form opens on what is in force: the switch, the caps (zero included) and the limits. The switch is never on unless sending is, so the first time it has to be turned on. Only the caps of a guard nothing has ever been asked of open on defaults (25,000 and 100,000 sats).
- **Changes:** writes `guard/authorization.json` on the `main` volume — a directory only the guard subcontainer mounts. The guard consumes it within seconds (deletes the file, records its id so a replay is inert), and sets the latch, the caps and the limits. Nothing is baked: the guard makes every payment itself, and this decides whether and how much. Disabling stops new payments at once; payments already in flight run to their end. An authorization with a limit out of range is refused whole.
- **Cost:** none to the running service; no restart.
- **Repeat safety:** idempotent per file; each run is a new authorization that replaces the caps.

### Release Payment (`release-payment`)

- **When:** the System page of the Admin UI lists a payment in flight that your node will never finish (its record says in flight, with no HTLC out, long after it was sent), or a pending payment "older than the guard's record" after updating from a version before 0.2.0:0.
- **Input:** the payment hash, as the System page shows it.
- **Changes:** writes `guard/release.json` on the `main` volume, where only the guard subcontainer can read it. The guard reads LND's record of the payment and acts on that, not on the request: a payment that succeeded is booked as spent and nothing is released; one that failed is released; for a payment the guard holds, only a record of that payment counts, and the request is refused if LND shows the record of an earlier attempt or of another payment of the same invoice; a pending payment the guard holds nothing for and LND has no record of is put down as failed; one that has not ended is released only if no HTLC of it is out, it is old enough (ten minutes for a payment the guard made; a day for one the guard holds nothing for or one LND has not made a first attempt at), and the guard has watched its record for ten minutes with no new attempt, so the first answer may be a time to ask again. A payment taken over from a version before 0.2.0:0 is never released while LND's record of it has not ended. A released payment is put down as failed, so its amount goes back to the identity; the guard goes on watching it, at most 64 at once, and counts it against the 24-hour cap if LND pays it after all. The request expires after ten minutes and is inert if replayed.
- **Cost:** none to the running service; no restart. Needs the service running and LND reachable.
- **Repeat safety:** safe to repeat; a payment already settled is reported as such. The warning matters: a payment released while LND has not finished with it is no longer counted against the 24-hour cap, and if LND pays it after all it is counted from then, but the identity has already been given the amount back.
- **Output:** a note that the request was written; the System page shows what the guard did.

### Rebake Credentials (`rebake-credentials`)

- **When:** after restoring a backup onto another LND, or when one of this service's credentials may have been copied. After LND's Revoke Macaroons the guard notices that its admin macaroon is refused, exits and is restarted to read the new one, which does the same thing; run this if the Credentials check has not gone green by itself.
- **Changes:** restarts the service. A guard that starts deletes the LND root key its receive credential is baked under and bakes a new one, so every credential an earlier run issued stops working at LND. LND's own macaroons (`admin`, `invoice`, `readonly`) and other services are not affected. Nothing else changes.
- **Cost:** a restart. Only while running.


### Configure Sites (`configure-sites`)

- **When:** to choose what one public domain shows at its root. Until 0.2.1:0 this was two actions, Upload Site (`upload-site`) and Remove Site (`remove-site`).
- **Input:** the domain, and what it shows, each choice opening its own fields:
  - **Default page**: no fields. The plain page that says Lightning addresses are served here.
  - **Uploaded files**: one `.zip` archive (at most 50 MB; StartOS receives it into `upload/` on the `main` volume, which nothing serves) and **Keep existing files** (off by default). The archive may be left out when the domain already has uploaded files, which are then served as they are.
  - **Shared volume**: the volume (a select of the granted volumes, by name; disabled while none is granted) and the folder on it as a path from the top of the volume, empty for the volume itself. A `.` or `..` segment is refused. Give the service access to the volume first, under Shared Volumes in StartOS; read-only is enough, and read-only is how it is mounted whatever the grant.
- **What the form opens on:** the domain select says beside each domain what it shows now, such as `example.com (Shared volume: sites/example.com)`. The select is built when the form opens, so that is always current. With one domain the fields open on that domain's site; with several nothing is preselected, because the fields cannot follow the domain chosen above them. The domain select also lists a domain that has left the interface while it still has uploaded files or a shared-volume setting; such a domain can only be set to Default page.
- **Changes:**
  - Default page deletes `sites/<domain>/` and removes the domain's entry in `sharedSites` in `store.json`. Nothing on a shared volume is touched.
  - Uploaded files changes the contents of `sites/<domain>/` and removes the domain's `sharedSites` entry if it had one. With Keep off the archive becomes the whole site: it is unpacked and checked in a hidden work folder first, then swapped in, so an archive that is refused leaves the current site untouched. With Keep on its files are added, replacing those with the same path and removing nothing.
  - Shared volume writes the domain's `sharedSites` entry. Nothing on the volume, and nothing in `sites/`: uploaded files stay where they are, unserved.
- **What the unpacker accepts** (`service/internal/site`, run once as `edge site install` in a throwaway container that mounts `upload/` and `sites/` and nothing else): a domain that is a DNS name, and a real folder (never a link) at `sites/<domain>`; an `index.html` at the top level, or inside a single folder wrapped around everything (what Finder and Explorer produce), which is then dropped from the paths. At most 2,000 files and 200 MB unpacked, measured as it is written and not taken from the archive's headers. An archive is refused whole if any name is absolute, climbs out with `..`, contains a control character or is not UTF-8, if a path is both a file and a folder, or if it is password-protected. A path listed twice is accepted and the later entry stands (Finder writes a file twice when a folder and the files in it were both selected). Left out without refusing: hidden files and folders (anything starting with a dot, so a zipped project folder does not publish its `.git` or `.env`; a top-level `.well-known` is the one exception), `__MACOSX`, `Thumbs.db` and `desktop.ini`, and links and special files. Files are installed `0644`, folders `0755`.
- **Cost:** none to the running service, and no restart, while the domain stays on uploaded files or the default page: edge checks for `sites/<domain>/index.html` on each request. A change to or from a shared volume is a change of setting, which restarts the service; that is when the volume is mounted into `edge`.
- **Repeat safety:** Default page is destructive for uploaded files (the action warns) and a second run finds nothing to remove. An upload with Keep off is destructive on rerun, with Keep on additive; the archive is deleted when the action ends, whether or not it succeeded. Shared volume is idempotent.
- **Output:** what the domain shows now and what was done: files installed and anything left out, files deleted, a shared folder let go of. For a shared volume, whether the folder is being served is the **Sites on shared volumes** health check's to say: the folder may be filled later.

## Tasks

| Task                 | Severity    | Raised when                                    | Cleared when                             |
| -------------------- | ----------- | ---------------------------------------------- | ---------------------------------------- |
| Set Admin Password   | `critical`  | No password hash is stored (fresh install)     | The action runs                          |

## Health Checks

| Check  | Daemon | Displayed as       | Method                                                    |
| ------ | ------ | ------------------ | --------------------------------------------------------- |
| guard  | guard  | Credentials        | `recv.macaroon` and the guard's `status.json` in `credentials/` (grace 60 s); see below |
| core   | core   | Admin UI           | port 8081 listening                                       |
| edge   | edge   | Public endpoints   | port 8080 listening                                       |
| domains | —     | Public domains     | the Public interface's TLS domains: lists them, or shows a waiting state telling the operator to add one |
| shared-sites | — | Sites on shared volumes | only while a served domain's site is on a shared volume: for each, `edge site probe` run in edge's container as `edge`, every 30 s |

Sites on shared volumes says for each such domain that it is served and from where, or the one thing in the way: access to the volume was taken back, the volume is not available or could not be mounted, the folder is missing or is a file, it has no `index.html`, `edge` may not read it, or it is a link that leads elsewhere. The look is made with the calls that serve the site, so it finds what a request would. A failure here stops nothing else.

Credentials says whether the guard has baked the receive credential and where sending stands: "Receive credential baked. Sending is off." (the default) or "Receive credential baked. Sending is on." There is no credential for sending to check: the guard makes every payment itself.

Credentials red with "Waiting for LND to unlock" and the others green means LND is locked or unreachable: the guard's `status.json` (in `credentials/`, also on the Admin UI's System page, with a summary on the dashboard) names the state and the last error. Public endpoints green does not mean invoices work; `core`'s log does.

## Backups and Restore

`main` and `startos`, excluding `credentials/**`, `run/**`, `upload/**` and `*.tmp`. `core/master.key` is included deliberately: a restore brings every identity, zap key and NWC pairing back working. Nothing in the backup is tied to a particular LND node; after restoring beside a different LND, run Rebake Credentials (or wait an hour). **A restore brings the sending authorization back with it:** `guard/state.json` holds whether sending is on and the two caps, so if sending was on when the backup was made it is on again, under the same caps, as soon as the guard has baked its credentials — on the same node or beside another. Disable it on the Admin UI dashboard, or run Configure Sending with other caps, if that is not wanted. Uninstalling does not revoke LND credentials. Any remaining receive credential expires within 24 hours; its root key stays in LND's macaroon store until removed with `lncli deletemacaroonid` or by LND's Revoke Macaroons action.

**A site on a shared volume is not in this backup.** The setting is (`store.json`); the files are the volume's, which StartOS backs up as an item of its own. A restored volume is a new volume with a new id and no grants, so after a restore the health check reports that the service no longer has access: grant the restored volume and choose it again in Configure Sites.

## Limitations and Differences

1. **Sending is off by default.** While it is off, new `pay_invoice` requests return `RESTRICTED`. The guard pays only BOLT11 invoices up to 7089 characters; it does not pay AMP invoices or keysend. The routing fee limit (see 7) is reserved from the identity's balance and counts toward both caps while the payment is in flight. Only the fee paid is booked on settlement. If the wallet's wait runs out first (75 seconds by default), it gets `OTHER`, not `PAYMENT_FAILED`, and the payment stays **pending**. Core asks the guard for the outcome even while sending is disabled. Do not turn sending back on to settle a pending payment.
2. **Public domains, HTTPS only.** Addresses need a public domain on the Public interface; Tor and `.local` cannot be resolved by payers, and a private domain (a name for the LAN or a VPN, which includes the `startos.internal` name StartOS gives every interface) is not taken for one. The relay URL in an identity's NWC strings is `wss://<its domain>/relay`. With several domains, a request that arrives for a host that is none of them (the `.local` name, the onion address, a bare IP) gets no identity's document and no site; with one domain every host is answered as that domain. See Domains.
3. **Identities are virtual wallets on one node.** Each has a ledger balance (received + operator adjustments − sent − in flight) that starts at zero, gates `pay_invoice` (`INSUFFICIENT_BALANCE`) and is what `get_balance` reports, regardless of any connection budget. Credits and debits in the Admin UI are bookkeeping only: nothing moves on the node, and the sum of all balances is not checked against channel liquidity, so a payment can still fail at LND. A debit is not limited to the balance, so an operator can take a balance below zero (to reverse a credit that was spent, say); `get_balance` then reports 0, never a negative number, since NIP-47 does not say a balance can be negative and several client libraries read it as unsigned. Adjustments appear in `list_transactions` as settled entries without an invoice (synthetic `payment_hash`, `metadata.adjustment: true`), as LNbits reports a top-up. `lookup_invoice` finds both directions for the identity, by payment hash or BOLT11 string: an invoice it issued or a payment it sent (pending, settled or failed); where one identity paid its own invoice, the connection that made the invoice gets the incoming side and a connection that only paid gets the outgoing one. Another identity's records are `NOT_FOUND`. Who a transaction was with comes from the zap request, in `metadata.nostr`: an incoming zap carries the request this service received (its `pubkey` is the sender); an outgoing payment carries whatever the paying app attached to `pay_invoice` as `metadata` (or a zap request sent as a JSON string in `description`), whose `p` tag is the recipient. An app that attaches nothing — Damus's zap button, as of its 2026-09 source — leaves the recipient unknown, and its wallet view says so; the `nwc: pay_invoice` log line shows what the app sent. That metadata is the app's own claim, kept as compact JSON up to 4,096 bytes and not checked against the invoice. A self-payment with none falls back to the zap request on this node's own invoice. A private zap's request is signed by a throwaway key with the real sender encrypted inside for the recipient; this service passes it on untouched and cannot read it. A `list_transactions` reply is one Nostr event and is trimmed to fit the relay (60,000 bytes of JSON on the embedded relay, 40,000 on any other): when a page is too large, settled entries lose their BOLT11 string first, then the oldest entries lose `metadata` (the zap request), then the oldest entries are dropped; payment hash, preimage, amounts and times are never removed from an entry that is sent.
4. **No BOLT12/BIP-353** in this release.
5. **The relay stores only** zap receipts and NWC info events, from keys this service knows; NWC requests, responses and notifications are ephemeral and never written to disk — requests and responses are held in memory for 60 seconds so that a wallet which asks before it subscribes (Damus does), or a request that arrives while `core`'s subscription is restarting, is not lost — and profiles, relay lists and notes are refused. It is not a general relay and is not advertised in NIP-05. An identity may run its NWC on a different relay instead (per-identity setting); the embedded relay is the default.
6. **Outbound connections go to public addresses only.** `core` connects only to public addresses, except for relays the operator configured (the embedded relay, an identity's receipt relays or NWC relay). A relay on the LAN that a zapper names in a zap request is skipped unless it is also listed on the identity; at most 16 relays from one zap request are tried.
7. **Lightning settings** (route hints, self-pay, invoice expiry, routing fee limit) live on the Admin UI dashboard and apply to new invoices and payments at once; `INVOICE_PRIVATE` and `INVOICE_EXPIRY_SECONDS` in core's environment only set the defaults before the operator first saves. Self-pay settles one of this node's own invoices between identities in the ledger (LND cannot route to itself): the payer is debited, the payee credited with the real preimage, the LND invoice is cancelled, no fee, and the guard's caps are not consumed. Only the invoice this service issued is settled this way: another invoice carrying the same payment hash, which anyone can make, is refused and paid in no way at all. With self-pay off such a payment is refused up front. The routing fee limit is what the guard passes to LND as `fee_limit_msat`: a percentage of the amount (0–10 %) with a floor (0–1000 sats), not both zero. The floor matters more than the percentage for zaps — most nodes charge a base fee of about a sat per hop whatever the amount, so a limit of 1 % of 3 sats finds no route. A payment needs amount + limit available in the identity's balance, so with the default a 1-sat zap needs 11 sats on hand and gets back whatever the route did not charge.
8. **Every Nostr event is logged** at info level: events received on the NWC subscription (kind, id, pubkey, `p`, relay), every NWC request with its method and outcome, every event this service publishes (kind, id, which relays accepted or failed), every zap request at the edge, and every event the relay accepts or rejects with the reason and the client IP; `edge` also writes one access-log line per HTTP request (client IP, method, path, status, duration, user agent). The client IP is the rightmost `X-Forwarded-For` the OS proxy sets. Events reaching `core` over Nostr carry no IP (the relay is the only process that sees the socket); the event id is shared between `edge`'s accept line and `core`'s received line, which is how to join them. Read `core`'s log for NWC and zaps, `edge`'s for the relay and HTTP.
9. **Liquidity on the dashboard is a reading, not a control.** The guard reads LND's channel list with the admin macaroon (core's credentials cannot) at most every 30 seconds and reports totals over its socket: what the node can send and receive across online channels (each side's balance less the reserve it must keep; routing fees and per-payment limits are not counted) and a row per channel. The page shows the two totals and the rows without that explanation. The dashboard warns when there is no room to receive, when channels are offline, and when the identities' balances add up to more than the node can send. None of it is exposed to wallets: NWC `get_balance` remains the identity's ledger balance. Amounts in the Admin UI are written as wallets write them: thousands separators and "sats" (`1,290,000 sats`, `1 sat`).
10. **Nostr Wallet Connect: what is implemented.** The five methods of NIP-47 (`pay_invoice`, `make_invoice`, `lookup_invoice`, `get_balance`, `get_info`) and three of the optional NWC specifications: **02** notifications (`payment_received`, `payment_sent`; kind 23197 under NIP-44 and kind 23196 under NIP-04), **05** `list_transactions`, and **06** metadata conventions (serialized metadata over 4,096 bytes is dropped). The info event and `get_info` list them as `extensions: 02 05 06`; NIP-44 is preferred, NIP-04 accepted, and anything else is answered with `UNSUPPORTED_ENCRYPTION`. Not implemented, and not advertised: hold invoices (03), keysend (04), connection deep links (07, 08), `lookup_payment` (09), BOLT12 (12), `get_budget` (13) and BIP-321 (321). `get_info` gives a connected app the node's alias and public key, as the method is defined. A connection's secret is shown once and never stored, as NIP-47 asks, so a lost connection string means a new connection. A request is run once, and only if its own timestamp is within five minutes of this service's clock: its id is written to the database before it runs, so a relay that delivers a request again, at once or after `core` has restarted, gets nothing, and neither does one that delivers a request late. A wallet whose clock is more than five minutes off is not answered; `core`'s log says why.
11. **The static site is static files and nothing else.** No server-side code, no per-path headers, no redirects. A domain's site is served only while `sites/<domain>/` holds an `index.html`; folders without one of their own are not listed; requests other than GET and HEAD are refused; and no path with a hidden segment is ever served (`/.env`, `/.git/…`, the installer's work folders), except under a top-level `/.well-known/`. An upload is one `.zip` archive and nothing else. Files put into `sites/<domain>/` by hand over SSH, and a folder on a shared volume, are served under the same rules, and no link in either leads out of the folder.
12. **Uploading a site needs a StartOS release with action file uploads, and shared volumes need StartOS 0.4.3**; the manifest's OS floor enforces both.
13. **The Admin UI runs no script.** Its content security policy allows none, so every page is plain HTML and forms: a destructive button opens an inline confirmation instead of a dialog, and a result (including a new NWC connection string) is put away by a link that reloads the page. Whole-number fields accept only digits and check the displayed range before converting units. A blank field means "none" only where the form offers it; lowering caps requires both amounts. The routing fee percentage accepts decimals. An identity's minimum and maximum payment accepted must lie between 1 sat and 10,000,000 sats. Each ledger adjustment and the identity's net adjustments are limited to 21 million BTC in either direction. Existing out-of-range totals that fit in `int64` can be corrected in steps. Sign-in has a per-client quota of ten attempts a minute, not a shared quota. At most two password hashes run at once; sign-in is briefly unavailable while both are busy. The password is 32 random characters. A session lasts 12 hours; its cookie is `HttpOnly` and `SameSite=Strict`, and `Secure` when the sign-in arrived over TLS (`X-Forwarded-Proto: https`), so that the browser never sends it in the clear afterwards. The dashboard carries what an operator acts on — identities, liquidity, sending caps, Lightning settings — and names any fault; the node, the guard and the credentials it bakes are on the **System** page.
14. **Payments are learned from LND's invoice stream, with a direct check behind it.** A settlement normally arrives on the stream within milliseconds. Because a stream can stall without ending, core also looks up its open invoices in LND every two minutes, restarts the stream if that finds a payment it should already have delivered, and asks LND about a single invoice when a wallet looks it up (NWC `lookup_invoice`, LUD-21 `verify`), limited to about one lookup every three seconds per invoice. Whichever path sees a payment first, it is settled, receipted and notified once.
15. **A payment in flight is reserved until LND says how it ended.** There is no timer after which the guard assumes a payment was spent or was not, so a payment a recipient holds counts against the 24-hour cap for as long as it is held, and the identity's balance holds its amount as pending for as long. A record LND leaves in flight for good (possible after a restart of LND at the wrong moment) would hold both for good; the Release Payment action is for that, and the System page lists the payments it could apply to. A pending payment the guard cannot answer for stays pending until the same action settles it: one from before the update to 0.2.0:0 that the earlier guard had already forgotten (it forgot after 24 hours) or that LND shows no record of from its own time, one older than the guard's own record (about a month); and one the guard lost sight of that LND has no record of, which also stays counted against the 24-hour cap for a day. A payment LND turns down before it begins (one to the node itself, for example) is reported as refused about a minute later, not at once: the guard does not take an error for a refusal until LND's record has twice shown nothing of the payment.

---

## Quick Reference for AI Consumers

```yaml
package_id: lightning-identity
image: built from ./Dockerfile # service/ (Go) → edge, core, guard on Alpine
architectures: [x86_64, aarch64]
subcontainers:
  prepare: { oneshot: prepare-volume.sh, user: root }
  guard: { binary: /usr/local/bin/guard, user: root -> drops to guard (uid 1003) after reading admin.macaroon into memory; exits on macaroon rotation so the runtime restarts it }
  core: { binary: /usr/local/bin/core, user: core, uid: 1002 }
  edge: { binary: /usr/local/bin/edge, user: edge, uid: 1001 }
volumes:
  main:
    edge/: edge rw
    core/: core rw # core.db, master.key
    identities/: core rw, edge ro # edge.json
    credentials/: guard rw, core ro # recv.macaroon, status.json
    guard/: guard rw
    run/guard/: guard rw, core rw # guard.sock
    run/core/: core rw, edge rw # edge-core.sock
    sites/<domain>/: edge ro (sites/), optional static site per domain # written by configure-sites
    upload/: no daemon # a site archive between upload and unpacking
  startos: not mounted # store.json
shared_volumes: true # a granted volume is mounted only while a served domain's site is on it: edge ro /mnt/volumes/<name>
file_models:
  - store.json # adminPasswordHash; sharedSites (domain, volume id, folder); primaryUrl (legacy, read only)
dependencies:
  - lnd # required, running, healthChecks [lnd]; mount volume `public` subpath `admin` ro into guard only
interfaces:
  public: { type: api, port: 8080, process: edge, paths: [/.well-known/lnurlp/*, /lnurlp/*, /.well-known/nostr.json, /relay, /health, /] }
  admin: { type: ui, port: 8081, process: core }
startos_managed_env_vars:
  - LND_REST_URL # bridge address; omitted until LND binds
  - LND_GRPC_ADDRESS # guard only; bridge address of LND's gRPC
  - DOMAINS # every TLS domain address of the Public interface, as URLs; omitted while there is none
  - LEGACY_DOMAIN # core and prepare: the host of the stored legacy primaryUrl; where identities and a site from before per-identity domains belong; omitted when there is none
  - ADMIN_PASSWORD_HASH # from store.json; omitted until set
  - SHARED_SITES # edge only: JSON, domain to { volume: mount path, path: folder }; omitted while no served domain's site is on a shared volume
actions: [set-admin-password, rebake-credentials, configure-sending, release-payment, configure-sites]
tasks:
  - { action: set-admin-password, severity: critical }
health_checks: [guard "Credentials", core "Admin UI", edge "Public endpoints", domains "Public domains", shared-sites "Sites on shared volumes" (only while one is set)]
credentials:
  receive: { methods: [GetInfo, AddInvoice, LookupInvoice, SubscribeInvoices, DecodePayReq, invoicesrpc.Invoices/CancelInvoice], caveats: [time-before 24h], renew: 1h, lnd_root_key_id: 5507420089548628854, root_key_deleted: on every guard start }
  spend: none # core holds no credential that can pay; the root key earlier versions used for one (5507420089566129764) is deleted on every guard start
guard_socket_requests: [status, rebake, lower_caps, disable_sending, pay, payment] # core only; raising caps, enabling and releasing a payment are actions
sending: { paid_by: guard (admin macaroon, routerrpc.Router/SendPaymentV2 over gRPC), core_holds: no credential that can pay, caps: [per payment, per rolling 24 h], limits: { payments_in_flight: 32 (1-128), pay_wait_seconds: 75 (5-300) }, amp_invoices: refused, max_invoice_chars: 7089 }
static_site: { action_input: one .zip, max_archive_mb: 50, max_unpacked_mb: 200, max_files: 2000, requires: index.html at top level (one wrapping folder allowed), skipped: [hidden files except top-level .well-known, __MACOSX, Thumbs.db, desktop.ini, links], modes: [replace (default), keep existing files], restart: none, unpacker: 'edge site install|remove -sites /sites -domain <domain>' in a temp container mounting upload/ and sites/ only, per_domain: sites/<domain>/ }
nwc: { nip47_methods: [pay_invoice, make_invoice, lookup_invoice, get_balance, get_info], extensions: ['02', '05', '06'], extension_methods: [list_transactions], notifications: [payment_received, payment_sent], notification_kinds: { nip44_v2: 23197, nip04: 23196 }, encryption: [nip44_v2, nip04], metadata_max_bytes: 4096, request_window_seconds: 300, request_runs: once (id recorded in core.db before it runs) }
```
