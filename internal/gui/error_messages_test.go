package gui

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

func TestUserErrorMessage(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	connect := "Could not connect. Check that the device is on and connected to the same network."
	generic := "Something went wrong. The diagnostics report has the details."
	tt := []struct {
		name string
		err  error
		want string
	}{
		// The hint is the fix: a generic message would hide it.
		{name: "chromecast unknown media type", err: fmt.Errorf("chromecast load: %w", fmt.Errorf("checkContentType %q: %w", "/", castprotocol.ErrUnknownContentType)),
			want: "Chromecast does not recognise this media type. Enable transcoding to play it."},
		{name: "plain message kept", err: errors.New("please select a device"), want: "please select a device"},
		{name: "appended hint kept", err: fmt.Errorf("%w. %s", utils.ErrBitmapSubtitles, "Select an external text subtitle file."),
			want: "image-based subtitles cannot be converted to text. Select an external text subtitle file."},
		{name: "user message wins over cause", err: withUserMessage("Station offline or unreachable", fmt.Errorf("chromecast load: %w", refused)),
			want: "Station offline or unreachable"},
		{name: "connection refused chain", err: fmt.Errorf("playAction: %w", fmt.Errorf("chromecast load: %w", refused)), want: connect},
		{name: "timeout", err: fmt.Errorf("connect: %w", context.DeadlineExceeded),
			want: "The device did not respond in time. Check that it is on and connected to the same network."},
		{name: "listen failure is not a device problem", err: fmt.Errorf("start server: %w", &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRINUSE}), want: generic},
		{name: "SOAP fault body hidden", err: fmt.Errorf("SendtoTV: %w", fmt.Errorf("%w %d: %s", soapcalls.ErrSOAPStatus, 500, "<s:Envelope><s:Fault>...</s:Fault></s:Envelope>")),
			want: "The device rejected the request. It may not support this media or action."},
		{name: "ffmpeg stderr hidden", err: fmt.Errorf("probe failed: %w: %s", &exec.ExitError{}, "[h264 @ 0x1] error while decoding\nInvalid data"),
			want: "FFmpeg could not process this media."},
		{name: "ffmpeg missing", err: fmt.Errorf("%s: %w", "/usr/bin/ffmpeg", exec.ErrNotFound),
			want: "ffmpeg is required. install it or update ffmpeg path in Settings"},
		{name: "missing file", err: fmt.Errorf("open media: %w", &os.PathError{Op: "open", Path: "/x.mp4", Err: os.ErrNotExist}),
			want: "The file could not be found."},
		{name: "airplay message reused", err: fmt.Errorf("Load: %w", airplay.ErrCannotFetch),
			want: "The receiver could not load the media from this computer. Check that a firewall is not blocking Go2TV."},
		{name: "unknown chain collapses", err: fmt.Errorf("setAVTransportSoapBuild DIDL error: %w", errors.New("xml: unsupported type")), want: generic},
		{name: "joined errors collapse", err: errors.Join(errors.New("a failed"), errors.New("b failed")), want: generic},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := userErrorMessage(tc.err); got != tc.want {
				t.Fatalf("userErrorMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}
