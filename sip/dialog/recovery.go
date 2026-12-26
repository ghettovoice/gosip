package dialog

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip/internal/diagcore"
)

// Restore reconstructs a fresh, unregistered dialog from a stable
// confirmed snapshot. It binds attempts for future sends without calling it
// or replaying transactions or lifecycle events. A restored UAS reports
// acknowledgment but retains no ACK message.
//
// A nil or typed-nil producer or an invalid, unsupported, unstable or terminal
// snapshot returns [ErrInvalidSnapshot]. The caller owns snapshot freshness
// and must register the returned dialog separately for managed exchanges.
func Restore(attempts RequestAttemptProducer, snap *Snapshot) (*Dialog, error) {
	return errors.Wrap2(diagcore.RestoreDialog(attempts, snap))
}
