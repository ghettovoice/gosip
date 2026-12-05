## 1. Standalone REGISTER exchange and ownership

- [ ] 1.1 Add `sip/registration` manager admission, validation and defensive copies, explicit Element binding, duplicate detection, and the initial operation handle. Test independent managers and registrars, admission failures, and repeatable wait and cancellation.
- [ ] 1.2 Build and send REGISTER with the registration sequence and stateful non-INVITE transactions. Reuse bounded authentication and redirect behavior, retain the successful destination, and handle one valid 423/Min-Expires retry. Test request identity, fresh branches, increasing CSeq, rejections, and the absence of dialog signaling or Outbound advertising.

## 2. Binding control and maintenance

- [ ] 2.1 Add binding handles and observable confirmation/outcomes. Implement add, manual refresh, atomic Contact replacement, and targeted unregister. Test distinct bindings, rejected replacements, and expiry parsing and matching against responses that include unrelated Contacts.
- [ ] 2.2 Implement per-binding automatic refresh and failure recovery with confirmed deadlines, superseded timer invalidation, and manual-only mode. Use an in-memory transport and deterministic time to cover shortened TTL, manual refresh racing a due timer, backoff, and expiration during failed recovery.
- [ ] 2.3 Implement bounded manager shutdown and registration stop without wire deregistration. Test state and worker retirement, cancellation racing a final response, rejection of new sends after the seal, and preservation of the borrowed Element.

## 3. UserAgent integration and verification

- [ ] 3.1 Add `ua.Register`, `RegisterOperation`, configured startup, and UA lifecycle integration using the same manager. Test both entry points, no network work during construction or attachment, and isolation from a standalone manager on the same Element.
- [ ] 3.2 Add a loopback REGISTER integration test with a registrar stub covering authentication, server-granted lifetime, and explicit removal. Verify unaffected UA operations, targeted race coverage, and project lint.
- [ ] 3.3 Document configured and dynamic startup, per-binding controls, and standalone use. Update the UA design and user documentation to distinguish shipped basic registration from deferred Outbound and registrar work.
