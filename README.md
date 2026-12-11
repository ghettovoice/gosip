# gosip

[![Go Reference](https://pkg.go.dev/badge/github.com/ghettovoice/gosip.svg)](https://pkg.go.dev/github.com/ghettovoice/gosip)
[![Tests](https://github.com/ghettovoice/gosip/actions/workflows/test.yml/badge.svg)](https://github.com/ghettovoice/gosip/actions/workflows/test.yml)
[![Coverage Status](https://coveralls.io/repos/github/ghettovoice/gosip/badge.svg?branch=master)](https://coveralls.io/github/ghettovoice/gosip?branch=master)
[![CodeQL](https://github.com/ghettovoice/gosip/actions/workflows/github-code-scanning/codeql/badge.svg)](https://github.com/ghettovoice/gosip/actions/workflows/github-code-scanning/codeql)

`gosip` provides building blocks for SIP applications in Go, based on
[RFC 3261](https://datatracker.ietf.org/doc/html/rfc3261).

The project is under active development and the public API may change between
releases.

## Current features

- SIP message parsing and rendering, typed headers, and SIP, SIPS, and TEL
  URIs.
- Pluggable packet and stream transports with connection pooling and
  [RFC 3263](https://datatracker.ietf.org/doc/html/rfc3263) DNS resolution.
- Client and server INVITE and non-INVITE transactions, including timers and
  retransmissions.
- Route-based stateful and stateless proxying.
- Optional Digest and Bearer authentication helpers.
- Attachable components and transport, transaction, and proxy statistics.
- Standalone and managed SIP dialogs, plus an endpoint user agent for MESSAGE,
  OPTIONS, INVITE sessions, BYE, and offered re-INVITE on established sessions.
- Outbound SIP registration (REGISTER), standalone or managed by the
  [UserAgent](./docs/useragent.md), with automatic refresh and explicit
  removal of individual bindings.

Server-side SIP registrar services are not implemented yet.

## Installation

```sh
go get github.com/ghettovoice/gosip
```

## Documentation

See the [documentation index](./docs/README.md) for detailed guides.

## Running tests

| Command | Runs | Coverage |
| --- | --- | --- |
| `task test:unit` | Tests that do not use real network I/O | `cover.unit.out` |
| `task test:integration` | Tests and runnable examples with real network I/O | `cover.integration.out` |
| `task test:all` (or `task test`) | Both groups | `cover.out` |

All three tasks enable race detection, vet, and atomic coverage by default.
Pass `RACE=false` to disable race detection for a run, for example
`task test:unit PACKAGE=sip/proxy RACE=false`. Use `TIMEOUT=5m` to override
the default per-package timeout, and `COUNT=3` to repeat the selected tests.

Name network integration tests `Test<Behavior>_Integration` and network
examples `Example<API>_integration`. Tests using `testing/synctest`, an
in-memory transport, or `net.Pipe` stay in the unit group unless they also use
real sockets. Use `test:all` for custom `-run` and `-skip` combinations.

## License

See [LICENSE](./LICENSE) file for a full text.
