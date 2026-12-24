package dialog

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// RestoreDialog reconstructs a fresh, unregistered dialog from a stable
// confirmed snapshot. It binds attempts for future sends without calling it
// or replaying transactions or lifecycle events. A restored UAS reports
// acknowledgment but retains no ACK message.
//
// A nil or typed-nil producer or an invalid, unsupported, unstable or terminal
// snapshot returns [ErrInvalidSnapshot]. The caller owns snapshot freshness
// and must register the returned dialog separately for managed exchanges.
func RestoreDialog(attempts RequestAttemptProducer, snap *Snapshot) (*Dialog, error) {
	return errors.Wrap2(dialogcore.RestoreDialog(attempts, snap))
}
