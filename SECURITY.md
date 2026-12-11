# Security Policy

This policy covers the Lightning Identity StartOS package: the code in this repository, any patches
it carries (the copies of khatru and go-nostr under `service/third_party/`), and how it configures
and runs Lightning Identity. Lightning Identity has no upstream project: the service itself is
developed here, under `service/`, so a vulnerability in it is reported here as well. A vulnerability
in LND or in StartOS belongs with that project; follow its own security policy.

## Reporting a vulnerability

Report privately, never in a public issue, pull request or discussion. Any of these reaches the
maintainer:

- GitHub: private vulnerability reporting on the maintainer's own repository,
  <https://github.com/lundog/lightning-identity-startos/security/advisories/new>
- Email: security@lundog.com
  - OpenPGP: `89BF F0EA 0FBC CC24 DBF6 1562 E893 5512 E68D AA5A`, from
    <https://mail-api.proton.me/pks/lookup?op=get&search=security@lundog.com>
- Nostr: a direct message to `npub1lund0g20kk4jdvhe3eljfpj85tz3r4ksgxssap685reuxv3dt4gsfh76mv`.
  A private direct message (NIP-17) is preferred; an older NIP-04 message is read too.

Do not use the advisory form of the Start9-Community repository: a report filed there does not
reach the maintainer.

Include:

- The package version exactly as StartOS shows it, such as `0.1.5:0`.
- What an attacker gains, and what access they need to start: the public interface alone, a place
  on the LAN, a paired Nostr Wallet Connect app, a signed-in Admin UI session, or code running in
  one of the service's processes.
- Steps to reproduce, ideally from a fresh install.
- Whether you want credit in the release notes, and the name to use.

## What to expect

- An acknowledgment within 72 hours.
- A fix released as a new version of the package, named in its release notes. Fixes are made to
  the latest released version only.
- Time to fix before anything is published: please do not disclose a report until the fix has been
  released.
