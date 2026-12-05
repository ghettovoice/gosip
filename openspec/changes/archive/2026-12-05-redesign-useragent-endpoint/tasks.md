## 1. Own and start the endpoint stack

- [x] 1.1 Refactor UserAgent construction around one private Element. Define transport, listener, and component options and ownership, validate configuration, and preserve operation, handler, and dialog configuration. Test inert construction, invalid inputs, and ownership boundaries.
- [x] 1.2 Implement one-shot Start using tracked transports and managed listeners. Forward managed runtime errors to the application. Test startup, listener bind rollback, runtime error delivery, startup context behavior, and startup/close races; reject calls before startup or after sealing.
- [x] 1.3 Bind outbound operations to the owned Element and replace the public Element hook surface with a private adapter. Keep capability and client transaction observer behavior. Migrate affected callers and prove an injected context Element cannot change the sender.

## 2. Order inbound dispatch and lifecycle

- [x] 2.1 Install configured roles ahead of UA dispatch. Implement local Request-URI matching, alias extension, and the unhandled-request hook and responder. Test matching dialogs, orphan tagged INVITE and CANCEL, transit-through-proxy versus local traffic, and fallback reply and decline.
- [x] 2.2 Implement graceful and forced endpoint shutdown with UA work sealed first, transport available during the bounded UA drain, then owned Element teardown. Cover active dialogs, late 2xx and retained re-INVITE replay, component cleanup, and callbacks and concurrent lifecycle calls.

## 3. Migrate and verify the endpoint contract

- [x] 3.1 Update UA fixtures, examples, and documentation to show New, Start, operations and shutdown with no caller Element wiring. Keep standalone Element and dialog composition examples and document component ordering, lifecycle ownership, and trunk matching.
- [x] 3.2 Add loopback coverage for the high-level UDP endpoint and mixed proxy/local traffic. Run project unit and integration suites, targeted lifecycle/dispatch race cases, lint, and strict OpenSpec validation. Leave the registration change unapplied and unchanged.
