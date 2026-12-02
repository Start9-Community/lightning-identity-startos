# third_party

Copies of two libraries the service depends on, used in place of the
released modules through the `replace` lines at the end of `go.mod` (and
`.sandbox/go.mod`).

| Copy | Module | Version | License |
|---|---|---|---|
| `khatru/` | `github.com/fiatjaf/khatru` | v0.19.1 | Unlicense (`khatru/LICENSE`) |
| `go-nostr/` | `github.com/nbd-wtf/go-nostr` | v0.52.3 | MIT (`go-nostr/LICENSE.md`) |

Only the packages this service builds or tests are here, and of each
package every file except its tests. Nothing else in the copies differs from
the release; `docs/design.md` § 17.4 says why the copies exist.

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

## Updating

Both libraries are in maintenance mode, and their successor
(`fiatjaf.com/nostr`) is not a replacement yet (§ 17.4). If either is
released again: copy the same packages from the new release, dropping
`*_test.go`, `go.sum` and `justfile`; add any package the build now needs
(`go list -deps -test ./... | grep -E 'go-nostr|khatru'` lists them); change
the version in `go.mod`'s `require` and in the table above; and run the whole
suite, under `-race` too.
