package registration_test

import (
	"context"

	"github.com/ghettovoice/gosip/sip/registration"
)

//nolint:testableexamples // Compile only: starting maintenance requires a live sender and an exclusively owned sequence.
func ExampleRestore() {
	// The application owns the sender, manager and latest saved sequence.
	resume := func(ctx context.Context, snd registration.StatefulRequestSender,
		snap registration.Snapshot, restoreOpts []registration.RestoreOptions, m *registration.Manager,
	) error {
		reg, err := registration.Restore(snd, snap, restoreOpts...)
		if err != nil {
			return err
		}
		if err := m.TrackRegistration(reg); err != nil {
			reg.Stop()
			return err
		}
		if err := reg.Start(ctx); err != nil {
			reg.Stop()
			return err
		}
		return nil
	}
	_ = resume
}
