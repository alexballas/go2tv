package airplaycast

import (
	"errors"

	"go2tv.app/go2tv/v2/airplay"
)

var (
	// ErrPairingRequired reports a receiver that needs a PIN pairing (Pair)
	// before Connect can succeed.
	ErrPairingRequired = errors.New("airplay: receiver needs pairing")
	// ErrUnsupportedReceiver reports a receiver whose access mode go2tv cannot
	// satisfy (password, current user or home members only).
	ErrUnsupportedReceiver = errors.New("airplay: receiver access mode not supported")
	// ErrNotConnected reports a control call without an active session.
	ErrNotConnected = errors.New("airplay: no active session")
	// ErrNoPINInput reports a PairConfig without a PIN source.
	ErrNoPINInput = errors.New("airplay: pairing needs a PIN input")
	// ErrNoAddr reports a Config or PairConfig without a receiver address.
	ErrNoAddr = errors.New("airplay: no receiver address")

	// ErrVolumeUnsupported reports a receiver rejecting volume requests.
	ErrVolumeUnsupported = airplay.ErrVolumeUnsupported
	// ErrNotSeekable reports a seek on a live item or one with no seekable range.
	ErrNotSeekable = airplay.ErrNotSeekable
)

// NotAccepted reports a receiver whose accept prompt went unanswered or was
// declined; a reconnect can show it again.
func NotAccepted(err error) bool {
	return errors.Is(err, airplay.ErrNotAccepted) || errors.Is(err, airplay.ErrPairingDeclined)
}
