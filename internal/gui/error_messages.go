package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/alexballas/refyne/v2/lang"

	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

// userError carries a translated message in front of a technical cause.
// Its text matches fmt.Errorf("%s: %w") so logs keep the cause.
type userError struct {
	msg string
	err error
}

func withUserMessage(msg string, err error) error { return &userError{msg: msg, err: err} }

func (e *userError) Error() string { return e.msg + ": " + e.err.Error() }
func (e *userError) Unwrap() error { return e.err }

// userErrorMessage is the short text an error dialog shows. Known causes get
// an actionable message, plain messages keep their text, and wrapped Go error
// chains or tool output collapse to a generic message: the full error is in
// the debug log.
func userErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	var ue *userError
	var ae *airplayError
	switch {
	case errors.As(err, &ue):
		return ue.msg
	case errors.As(err, &ae):
		return ae.msg
	}
	if msg := airplayErrorMessage(err); msg != err.Error() {
		return msg
	}

	var netErr net.Error
	var opErr *net.OpError
	var dnsErr *net.DNSError
	var exitErr *exec.ExitError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return lang.L("The device did not respond in time. Check that it is on and connected to the same network.")
	case errors.Is(err, castprotocol.ErrUnknownContentType):
		return lang.L("Chromecast does not recognise this media type. Enable transcoding to play it.")
	case errors.Is(err, castprotocol.ErrCastDisconnected):
		return lang.L("The connection to the device was lost.")
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH),
		errors.As(err, &opErr) && opErr.Op == "dial", errors.As(err, &dnsErr):
		return lang.L("Could not connect. Check that the device is on and connected to the same network.")
	case errors.Is(err, soapcalls.ErrSOAPStatus):
		return lang.L("The device rejected the request. It may not support this media or action.")
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, utils.ErrFFmpegUnavailable):
		return lang.L("ffmpeg is required. install it or update ffmpeg path in Settings")
	case errors.As(err, &exitErr):
		return lang.L("FFmpeg could not process this media.")
	case errors.Is(err, os.ErrNotExist):
		return lang.L("The file could not be found.")
	case errors.Is(err, os.ErrPermission):
		return lang.L("Permission denied while opening the file.")
	case isErrorChain(err):
		return lang.L("Something went wrong. The diagnostics report has the details.")
	}
	return strings.ReplaceAll(err.Error(), ": ", "\n")
}

// isErrorChain reports Go context wrapping ("func: %w") or joined errors,
// whose text is meant for logs. Wrapping that appends a hint ("%w. hint")
// stays readable and is not a chain.
func isErrorChain(err error) bool {
	for err != nil {
		switch u := err.(type) {
		case interface{ Unwrap() []error }:
			return len(u.Unwrap()) > 0
		case interface{ Unwrap() error }:
			inner := u.Unwrap()
			if inner != nil && strings.Contains(err.Error(), ": "+inner.Error()) {
				return true
			}
			err = inner
		default:
			return false
		}
	}
	return false
}

// logDialogError keeps the full error for diagnostics when the dialog hides it.
func logDialogError(w io.Writer, err error) {
	if w == nil || err == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "error dialog: %v\n", err)
}
