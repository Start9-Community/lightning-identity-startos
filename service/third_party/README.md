# third_party

Copies of two libraries the service depends on, used in place of the
released modules through the `replace` lines at the end of `go.mod` (and
`.sandbox/go.mod`).

| Copy | Module | Version | License |
|---|---|---|---|
| `khatru/` | `github.com/fiatjaf/khatru` | v0.19.1 | Unlicense (`khatru/LICENSE`) |
| `go-nostr/` | `github.com/nbd-wtf/go-nostr` | v0.52.3 | MIT (`go-nostr/LICENSE.md`) |

Only the packages this service builds or tests are here, and of each
package every file except its tests. The copies differ from the release only
by the changes listed below; `docs/design.md` § 17.4 says why they exist.

## Changes

`internal/relay/churn_test.go` covers the subscription-list and
connection-field locks under `-race`.

- **khatru: the subscription list** (`relay.go`, `listener.go`,
  `get-started.go`). An event was sent to the matching subscriptions by
  walking `Relay.listeners` with no lock, while other connections' REQ and
  CLOSE appended to the list and swapped entries out of it under
  `clientsMutex`. Each relay's list now has a lock of its own
  (`listenersMu`), taken wherever the list is changed, and an event is sent
  from a copy of the list taken under it, so a slow client holds up no REQ
  or CLOSE.
- **go-nostr: a connection closing** (`relay.go`). When a connection ended,
  its writing goroutine cleared `Relay.Connection` and read
  `Relay.ConnectionError` while its reading goroutine set
  `ConnectionError`, and `Close` and `Subscribe` read `Connection`, without
  a common lock. Those accesses now take `connMu`. Code outside the library
  that reads the two exported fields is not covered; nothing in this service
  does.
- **go-nostr: publish acknowledgment** (`relay.go`). The read loop hands
  the acknowledgment to the publisher through a buffered channel. A
  connection that ends without acknowledging the event is not counted as
  accepting it (`TestPublishRequiresRelayAcknowledgment`).

`git log -p -- service/third_party` shows the copies as released and then
these changes on their own.

## Checking a copy against its release

The released files are in the module cache once the versions above have
been downloaded (`go mod download github.com/fiatjaf/khatru@v0.19.1
github.com/nbd-wtf/go-nostr@v0.52.3`). Each copied file should be identical:

```sh
cd third_party/khatru && find . -type f | while read -r f; do
  cmp -s "$f" "$(go env GOMODCACHE)/github.com/fiatjaf/khatru@v0.19.1/$f" || echo "differs: $f"
done
```

and the same for `go-nostr/` against `github.com/nbd-wtf/go-nostr@v0.52.3`.
It lists exactly the files the changes above touch.

## Updating

Both libraries are in maintenance mode, and their successor
(`fiatjaf.com/nostr`) is not a replacement yet (§ 17.4). If either is
released again: copy the same packages from the new release, dropping
`*_test.go`, `go.sum` and `justfile`; add any package the build now needs
(`go list -deps -test ./... | grep -E 'go-nostr|khatru'` lists them); apply
the changes above again unless the release has fixed them; change the version
in `go.mod`'s `require` and in the table above; and run the whole suite,
under `-race` too.
