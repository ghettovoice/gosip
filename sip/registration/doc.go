// Package registration provides standalone SIP client registrations.
//
// A registration borrows the [StatefulRequestSender] passed to [New], typically
// a `*sip.Element`. The sender remains caller-owned; [Registration.Stop],
// [Manager.Close], and [Manager.Shutdown] never close or shut it down.
// Construction and tracking send nothing. Start admits asynchronous startup
// once. A fresh registration sends an initial REGISTER; [Restore] instead
// prepares dormant bindings whose maintenance resumes at Start. Stop seals
// the registration locally without sending a zero-expiry request.
//
// [Registration.Start] now returns only an admission error, not a SIP response.
// Cancellation before admission leaves the registration idle and retryable.
// After admission, canceling the caller's context has no effect. Subscribe
// before starting a fresh registration to observe its initial outcome.
//
//	reg, err := registration.New(elm, aor, contact, registrar)
//	if err != nil {
//		return err
//	}
//	defer reg.Stop()
//
//	defer reg.BindEventHandler(handler)()
//	if err := reg.Start(ctx); err != nil {
//		return err
//	}
//	// Keep the registration alive until the application is done.
//
// Ignore the pending [EventKindReplay]. Inspect the first [EventKindConfirmed]
// or [EventKindExchangeFailed] event's Snapshot.Response and Snapshot.Error.
// Ordinary rejections carry a final response without a local error. Use an
// application channel if the caller needs to wait.
//
// A Manager is optional. Track a registration before Start when lookup or
// coordinated shutdown is needed. Lookup uses only the configured AOR and
// registrar identity, not a resolved or redirected destination. A subscription
// first replays current binding state.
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
//	if err := reg.Start(ctx); err != nil {
//		return err
//	}
//
// Event snapshots are detached per subscriber. Registration and manager
// lifecycle operations do not wait for application callbacks. Shutdown waits
// only for already-started registration exchange leases, bounded by the
// caller's context.
//
// # Recovery
//
// Persist [Registration.Snapshot] or commits from [Registration.BindSnapshotHandler]
// as versioned JSON, not individual [BindingSnapshot] values. Snapshots are
// latest-state recovery, not an event log. Handler delivery is latest-only:
// a slow subscriber can skip intermediate revisions. A snapshot records the
// registration binding defaults separately from each binding's explicit
// settings so automatic defaults still apply to later additions. The
// application must ensure exclusive ownership, a current CSeq and reachable
// saved Contacts. If a crash may have lost a CSeq allocation, start fresh with [New].
//
// [Restore] borrows a sender and takes runtime settings from [RestoreOptions].
// Start resumes absolute deadlines or queues automatic bindings immediately
// with [RestorePolicyRefreshImmediately]. Expired automatic bindings are
// inactive and need confirmation again, but expiry does not cancel a pending
// retry. Resume preserves a future retry, including one extended by
// Retry-After; immediate policy queues one exchange at startup instead.
// Manual bindings still expire but never send automatically. Restore strictly
// rejects malformed, unsafe, downgraded, or revision-exhausted input. Capture
// fails closed with [ErrInvalidSnapshot] rather than wrapping the revision space.
package registration
