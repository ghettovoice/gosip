// Package useragent provides a SIP user-agent endpoint built on the core
// [sip.Element] runtime.
//
// A [UserAgent] owns one private [sip.Element]. [New] validates and copies its
// [Options] and, on success, takes ownership of the configured transports,
// listeners, and components without performing network I/O. When no
// transports are configured, startup creates one built-in transport per
// configured UDP or TCP listener protocol, or a single outbound UDP
// transport when there are no listeners; other protocols always require
// explicit transports. No listener is bound implicitly. [UserAgent.Start]
// is the one-shot admission point that
// tracks transports, attaches configured components, binds the configured
// listeners, resolves the effective Contact, prepares configured
// registrations, and starts the endpoint runtime. Configured components run ahead
// of the agent's private inbound adapter, so optional roles such as a proxy or
// redirector keep their standalone semantics: scope their MatchRequest
// predicates to the requests they own, because a broad predicate can claim a
// local request before endpoint dispatch.
//
// Start admission is precise. A context already canceled before admission is
// rejected without consuming the one-shot start, so Start may be retried with
// a live context. Once startup is admitted, a startup or bind failure seals
// the endpoint and rolls back its owned resources. If the caller's context
// ends while startup is still in progress, startup fails and rollback closes
// partially transferred resources. When startup completes successfully,
// Start cancels only the startup admission scope as bookkeeping; because the
// Element runtime is detached, that cancellation does not stop a live
// listener. Start errors are therefore synchronous construction/lifecycle
// failures; asynchronous transport, transaction, and serving failures after
// startup are reported through [Options.OnRuntimeError]. Observe those errors
// and close from outside the callback if needed: Close and Shutdown must not
// be invoked synchronously from a runtime-error callback or any other
// callback they may drain.
//
// Operations use ordinary contexts. The endpoint that sends or receives the
// work is the agent's owned endpoint, never an element borrowed through
// context. Inbound routing gives registered dialogs and owned INVITE/CANCEL
// correlation priority. Standalone requests are local only when their
// Request-URI is exactly the configured address of record or effective
// Contact; [Options.MatchLocalRequest] may extend that identity match with
// application knowledge such as an alias, but matching is not authorization
// and must not be treated as authentication or access control. A local
// request with no applicable handler, a non-local request, and an unmatched
// exchange can be inspected through [Options.OnUnhandledRequest]. The hook is
// synchronous: sending a final response through [UnhandledRequest.Respond] or
// returning handled consumes the request, while a plain decline passes it
// downstream in the inbound chain unchanged. No fallback transaction exists
// merely because the hook ran; one is created only when a response is needed.
//
// [UserAgent.Shutdown] gracefully seals and drains user-agent work before
// shutting down the owned Element, its components, and its transports.
// [UserAgent.Close] is the forced seal: it does not start a graceful UA BYE,
// though Element transaction cleanup may make its documented best-effort
// protocol cancellation. Endpoint resource cleanup can continue beyond the
// caller's context budget. Both lifecycle operations stop registration
// maintenance locally. Neither removes registrar bindings; call
// [registration.Binding.Unregister] before shutdown when remote removal is
// required. Neither operation transfers live sessions to another endpoint.
//
// Outgoing operations optionally follow redirect responses under a
// [RedirectPolicy]. The chain is bounded by maximum depth, a shared logical
// send budget, and one operation-wide deadline. Every candidate target is
// gated before use, visited targets detect loops, and a secured operation
// never follows a downgrade from SIPS to plain SIP.
//
// Every user agent owns a private [dialog.Manager]. Inbound dialog requests are
// routed before standalone method dispatch. [UserAgent.DoInvite] publishes a
// [Session] for every usable confirmed fork once that branch's ACK left the
// endpoint; an accepted inbound INVITE publishes after the 2xx send,
// without waiting for a matching ACK. A [Session] exposes the bound dialog,
// a sticky Done signal,
// concurrency-safe shared-BYE termination, termination subscriptions, and
// re-INVITE. Offer and answer content stays application-owned and opaque.
// [UserAgent.LookupDialog] finds public dialogs by ID, and
// [UserAgent.LookupSession] finds their published sessions.
// [Session.BindSnapshotHandler] delivers the current stable or final
// [SessionSnapshot] and subsequent commits. [UserAgent.BindSessionSnapshotHandler]
// receives only future commits across public sessions. Both deliver detached
// copies asynchronously in revision order per leg and subscription.
// [Session.Snapshot] requires a stable acknowledged leg or returns a
// non-restorable final commit after termination. [UserAgent.RestoreSession]
// attaches a saved stable leg before Start or while running without signaling
// or replaying setup. Applications provide persistence, cross-process
// fencing, identity, authentication, media and reachability.
//
// [Options.Registrations] and dynamic [UserAgent.DoRegister] use the endpoint's
// effective Contact. Startup does not wait for registrar readiness. Only
// DoRegister returns a [RegisterOperation], limited to its initial exchange.
//
// [UserAgent.RestoreRegistration] accepts an application-owned [registration.Snapshot]
// before startup or while running. Supply only the restore policy. The UA
// provides runtime settings and starts maintenance; never call [registration.Registration.Start]
// on managed handles. Saved Contacts must remain reachable. Before startup,
// [UserAgent.LookupRegistration] finds only staged restores. Stopping one
// removes it synchronously and permits restoring the same registrar again;
// failed or canceled startup stops staged handles without traffic. Use binding
// snapshots and [registration.Event] replay to observe readiness.
//
// Standalone applications can use [registration.New] or [registration.Restore]
// with their own Element and optional [registration.Manager].
// SIP Outbound flow registration, Service-Route processing, and the
// server-side Registrar are not implemented.
package useragent
