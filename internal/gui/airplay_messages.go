package gui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
)

// errAirPlayTranscodeTried marks media refused although transcoded, or with
// Transcode on: enabling it cannot help.
var errAirPlayTranscodeTried = errors.New("transcode already tried")

// airplayRefusedError marks err with errAirPlayTranscodeTried when the
// receiver refused media with tried set.
func airplayRefusedError(err error, tried bool) error {
	if tried && (errors.Is(err, airplay.ErrCouldNotPlay) || errors.Is(err, airplay.ErrRefused)) {
		return fmt.Errorf("%w: %w", errAirPlayTranscodeTried, err)
	}
	return err
}

// airplayRefusedMessage is the message for media the receiver refused, with
// the receiver's own error code if it gave one.
func airplayRefusedMessage(err error) string {
	msg := lang.L("The receiver could not play this media. Enable Transcode and try again.")
	if errors.Is(err, errAirPlayTranscodeTried) {
		msg = lang.L("The receiver could not play this media. Restart the receiver and try again, or try another file.")
	}
	if re, ok := errors.AsType[*airplay.ReceiverError](err); ok {
		msg += " " + fmt.Sprintf(lang.L("Receiver error: %d."), re.Code)
	}
	return msg
}

// airplayErrorMessage turns an AirPlay error into what the user can act on.
// Unknown errors keep their own text.
func airplayErrorMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errWrongAirPlayPassword):
		return lang.L("The AirPlay password was wrong. Start the cast again to enter it again.")
	case errors.Is(err, airplay.ErrWrongPIN):
		return lang.L("The AirPlay PIN was wrong. Start the cast again to get a new PIN.")
	case errors.Is(err, airplay.ErrNotAccepted), errors.Is(err, airplay.ErrPairingDeclined):
		return lang.L("The AirPlay request was declined or not answered on the receiver. Cast again and accept it there.")
	case errors.Is(err, airplay.ErrDenied):
		return lang.L("The receiver denied access. Check that its AirPlay settings allow this device.")
	case errors.Is(err, airplay.ErrMaxPeers):
		return lang.L("The receiver has too many paired devices. Remove one in its AirPlay settings and try again.")
	case errors.Is(err, airplay.ErrPairingBusy), errors.Is(err, airplay.ErrPairingBackoff):
		return lang.L("The receiver is busy or refused too many attempts. Wait a minute and try again.")
	case errors.Is(err, airplaycast.ErrUnsupportedReceiver):
		return lang.L("This receiver limits AirPlay to some users. Allow AirPlay for everyone on the same network.")
	case errors.Is(err, airplay.ErrPasswordRequired):
		return lang.L("This receiver requires its AirPlay password. Start the cast again to enter it.")
	case errors.Is(err, airplay.ErrCannotFetch):
		return lang.L("The receiver could not load the media from this computer. Check that a firewall is not blocking Go2TV.")
	case errors.Is(err, airplaymedia.ErrImageNeedsFFmpeg):
		return lang.L("AirPlay needs FFmpeg to show images. Install it or set its path in Settings.")
	case errors.Is(err, airplaymedia.ErrNotMedia):
		return lang.L("This file is not a playable media file.")
	case errors.Is(err, airplaymedia.ErrDolbyVisionFFmpeg):
		return lang.L("This Dolby Vision video needs FFmpeg 6.1 or newer to play over AirPlay. Update FFmpeg or set its path in Settings.")
	case errors.Is(err, airplaymedia.ErrSpeakerNeedsFFmpeg):
		return lang.L("AirPlay speakers need FFmpeg to play audio. Install it or set its path in Settings.")
	case errors.Is(err, airplaymedia.ErrSpeakerAudioOnly):
		return lang.L("Video/Image file not supported by audio-only device")
	case errors.Is(err, airplay.ErrPTPPorts):
		return lang.L("This speaker needs PTP timing on UDP ports 319 and 320, which Go2TV could not open. Quit other AirPlay apps that use them, such as shairport-sync or OwnTone.") + airplayPTPPortsHint() + airplayNTPHint(err)
	case errors.Is(err, airplay.ErrNoPTPReply):
		return lang.L("The speaker did not answer PTP timing. Check that a firewall allows UDP ports 319 and 320.") + airplayNTPHint(err)
	case errors.Is(err, airplay.ErrNeedsPTP):
		return lang.L("This speaker needs PTP timing, which Go2TV cannot provide on this device or network.") + airplayNTPHint(err)
	case errors.Is(err, airplay.ErrSetupRefused):
		return lang.L("The receiver refused the AirPlay session. It may not support this kind of stream, such as video on a speaker.")
	case errors.Is(err, airplay.ErrAudioSource):
		return lang.L("This audio could not be decoded for the AirPlay speaker.")
	case errors.Is(err, airplaymedia.ErrFFmpegRequired):
		return lang.L("This media needs FFmpeg to play over AirPlay. Install it or set its path in Settings.")
	case errors.Is(err, airplay.ErrCouldNotPlay), errors.Is(err, airplay.ErrRefused):
		return airplayRefusedMessage(err)
	case errors.Is(err, airplaycast.ErrVolumeUnsupported):
		return lang.L("This receiver does not allow volume control over AirPlay.")
	case errors.Is(err, airplay.ErrConnectionLost), errors.Is(err, airplay.ErrReceiverGone),
		errors.Is(err, airplay.ErrReceiverClosed), errors.Is(err, airplaycast.ErrNotConnected):
		return lang.L("The connection to the AirPlay receiver was lost.")
	case errors.Is(err, airplaycast.ErrPairingRequired):
		return lang.L("Pair with the AirPlay receiver to cast to it.")
	}
	return err.Error()
}

// airplayPTPPortsHint is how Linux lets Go2TV bind ports below 1024, or "".
// AppImage and Flatpak run a copy setcap cannot mark.
func airplayPTPPortsHint() string {
	if runtime.GOOS != "linux" || os.Getenv("APPIMAGE") != "" || os.Getenv("FLATPAK_ID") != "" {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "go2tv"
	}
	return " " + fmt.Sprintf(lang.L("Or allow them with: sudo setcap cap_net_bind_service=+ep %s"), exe)
}

// airplayNTPHint notes a speaker that never asked for NTP timing before the
// PTP retry: a firewall may have dropped it, or "".
func airplayNTPHint(err error) string {
	if !errors.Is(err, airplay.ErrNoNTPRequest) {
		return ""
	}
	return " " + lang.L("It also never asked for NTP timing: if it does not need PTP, check that a firewall allows UDP from the speaker.")
}

// airplayPairingName is how the pairings list names a receiver.
func airplayPairingName(rec airplaycreds.Record) string {
	for _, name := range []string{rec.Name, rec.Addr, rec.ReceiverID, rec.DeviceID} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "AirPlay"
}

// sortAirPlayPairings orders the pairings list by name, ignoring case.
func sortAirPlayPairings(recs []airplaycreds.Record) {
	slices.SortFunc(recs, func(a, b airplaycreds.Record) int {
		return strings.Compare(strings.ToLower(airplayPairingName(a)), strings.ToLower(airplayPairingName(b)))
	})
}

// airplayForgetPrompt asks to confirm forgetting rec, listed as name.
func airplayForgetPrompt(rec airplaycreds.Record, name string) string {
	if rec.Password != "" {
		return fmt.Sprintf(lang.L("Forget %s? Casting to it will ask for its AirPlay password."), name)
	}
	return fmt.Sprintf(lang.L("Forget %s? Casting to it will ask for a new PIN."), name)
}

// airplayUserError is err with airplayErrorMessage as its text, or nil when
// the user cancelled; check() ignores nil.
func airplayUserError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return nil
	}
	return &airplayError{msg: airplayErrorMessage(err), err: err}
}

type airplayError struct {
	msg string
	err error
}

func (e *airplayError) Error() string { return e.msg }
func (e *airplayError) Unwrap() error { return e.err }
