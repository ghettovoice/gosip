// Package registration provides standalone SIP client registrations.
//
// A registration borrows the [StatefulRequestSender] passed to [New], typically
// a `*sip.Element`. The sender remains caller-owned; [Registration.Stop],
// [Manager.Close], and [Manager.Shutdown] never close or shut it down.
// Construction and tracking send nothing. Start sends the initial REGISTER at
// most once, and Stop seals the registration locally without sending a
// zero-expiry deregistration request.
//
// The minimal standalone flow checks both the local operation error and the
// final SIP status. An initial final response is exchange evidence, not proof
// that the binding is ready: successful Contact and expiry confirmation are
// reported through the binding snapshot and events.
//
//	reg, err := registration.New(elm, registration.Options{
//		AOR:       aor,
//		Contact:   contact,
//		Registrar: registrar,
//	})
//	if err != nil {
//		return err
//	}
//	defer reg.Stop()
//
//	res, err := reg.Start(ctx)
//	if err != nil {
//		return err
//	}
//	if res == nil || !res.Status().IsSuccessful() {
//		return errRegistrationRejected
//	}
//
// A nil error means the exchange reached a final outcome. It does not mean
// that every ordinary final SIP response is a success: non-2xx responses are
// returned as evidence with a nil error, while transport, cancellation,
// closure, and malformed or unconfirmed success outcomes are errors.
//
// A Manager is optional. Track a registration before Start when lookup or
// coordinated shutdown is needed. Lookup uses only the configured AOR and
// registrar identity, not a resolved or redirected destination. A subscription
// first replays current binding state, so the caller does not need to retain
// the Start response merely to reconstruct state later.
//
//	var manager registration.Manager
//	if err := manager.TrackRegistration(reg); err != nil {
//		return err
//	}
//
//	unbind := func() {}
//	got, ok := manager.LookupRegistration(aor, registrar)
//	if ok {
//		unbind = got.BindEventHandler(registration.EventHandlerFunc(
//			func(event registration.Event) {
//				// Inspect event.Snapshot; it is detached and may be retained.
//			},
//		))
//	}
//	defer unbind()
//
//	res, err := reg.Start(ctx)
//
// Event snapshots are detached per subscriber. Registration and manager
// lifecycle operations do not wait for application callbacks. Shutdown waits
// only for already-started registration exchange leases, bounded by the
// caller's context.
package registration
