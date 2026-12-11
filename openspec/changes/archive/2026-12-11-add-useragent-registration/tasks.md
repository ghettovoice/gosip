# Tasks

## 1. Standalone REGISTER exchange and ownership

- [x] 1.1 Add inert `registration.New(elm, opts ...Options)` and direct `Registration.Start` without a manager. Add `Manager.TrackRegistration` for existing registrations, duplicate detection, and lookup by AOR and configured registrar. Test validation and defensive copies, explicit Element selection, duplicate tracking and startup, lookup before and after startup, and startup cancellation.
- [x] 1.2 Build and send REGISTER with the registration sequence and stateful non-INVITE transactions. Use the authenticator directly and share only public `sip.RedirectTargets` with other SIP clients. Retain the successful destination and handle bounded retries including one valid 423/Min-Expires retry. Test candidate ordering, filtering and detached URIs from outside `sip`, request identity, fresh branches, increasing CSeq, stable lookup across routing changes, rejections, and absence of dialog signaling or Outbound advertising.

## 2. Binding control and maintenance

- [x] 2.1 Add binding handles and observable confirmation/outcomes. Implement add, manual refresh, atomic Contact replacement, and targeted unregister. Test distinct bindings, rejected replacements, and expiry parsing and matching against responses that include unrelated Contacts.
- [x] 2.2 Implement per-binding automatic refresh and failure recovery with confirmed deadlines, superseded timer invalidation, and manual-only mode. Use an in-memory transport and deterministic time to cover shortened TTL, manual refresh racing a due timer, backoff, and expiration during failed recovery.
- [x] 2.3 Implement standalone registration stop and bounded shutdown of tracked registrations without wire deregistration. Test state and worker retirement, cancellation racing a final response, rejection of new sends after the seal, and preservation of the borrowed Element.
- [x] 2.4 Add typed registration events and replay of current binding state. Test an already completed first exchange, a subscription racing a commit, refresh failure followed by expiry, explicit removal, and unbind. Document standalone lookup and subscription alongside the manager API.

## 3. UserAgent integration and verification

- [x] 3.1 Integrate configured registration into `ua.Start`, dynamic `ua.Register`, `LookupRegistration`, and shutdown of the owned manager before the Element. Add the UA-only `RegisterOperation` over `Registration.Start`. Test repeatable waits, waiter-only cancellation, cancellation racing the startup commit, both startup paths, no REGISTER on failed startup, independent registrars, ignored foreign context Element, lookup without an operation, and shutdown isolation.
- [x] 3.2 Add a loopback REGISTER integration test with a registrar stub covering authentication, server-granted lifetime, and explicit removal. Verify unaffected UA operations, targeted race coverage, and project lint.
- [x] 3.3 Update the UA guide and design roadmap with configured and dynamic startup, `LookupRegistration`, binding events and controls. Show that request operations are UA-only, state replay works without them, and refresh can be automatic or manual. Distinguish basic registration from deferred Outbound and registrar work.
