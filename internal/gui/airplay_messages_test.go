package gui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strconv"
	"testing"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
)

func TestAirPlayErrorMessage(t *testing.T) {
	tt := []struct {
		name string
		err  error
		want string
	}{
		{name: "wrong PIN after retries", err: fmt.Errorf("runAirPlayPairing: %w", fmt.Errorf("Pair: %w: %w", airplay.ErrPairingRejected, airplay.ErrWrongPIN)),
			want: "The AirPlay PIN was wrong. Start the cast again to get a new PIN."},
		{name: "accept prompt unanswered", err: fmt.Errorf("connectAirPlayForAction: %w", fmt.Errorf("Connect: %w", airplay.ErrNotAccepted)),
			want: "The AirPlay request was declined or not answered on the receiver. Cast again and accept it there."},
		{name: "pairing declined", err: fmt.Errorf("Pair: %w", airplay.ErrPairingDeclined),
			want: "The AirPlay request was declined or not answered on the receiver. Cast again and accept it there."},
		{name: "access denied", err: fmt.Errorf("Connect: %w", airplay.ErrDenied),
			want: "The receiver denied access. Check that its AirPlay settings allow this device."},
		{name: "too many pairings is not busy", err: fmt.Errorf("Pair: %w: %w", airplay.ErrPairingRejected, airplay.ErrMaxPeers),
			want: "The receiver has too many paired devices. Remove one in its AirPlay settings and try again."},
		{name: "backoff", err: fmt.Errorf("Pair: %w: %w", airplay.ErrPairingRejected, airplay.ErrPairingBackoff),
			want: "The receiver is busy or refused too many attempts. Wait a minute and try again."},
		{name: "busy", err: fmt.Errorf("Connect: %w", airplay.ErrPairingBusy),
			want: "The receiver is busy or refused too many attempts. Wait a minute and try again."},
		{name: "wrong password after retries", err: fmt.Errorf("runAirPlayPairing: %w: %w", errWrongAirPlayPassword, fmt.Errorf("Pair: %w", airplay.ErrWrongPIN)),
			want: "The AirPlay password was wrong. Start the cast again to enter it again."},
		{name: "password receiver is not unsupported", err: fmt.Errorf("Connect: %w: %w", airplaycast.ErrPairingRequired, airplay.ErrPasswordRequired),
			want: "This receiver requires its AirPlay password. Start the cast again to enter it."},
		{name: "receiver limited to some users", err: fmt.Errorf("Connect: %w", airplaycast.ErrUnsupportedReceiver),
			want: "This receiver limits AirPlay to some users. Allow AirPlay for everyone on the same network."},
		{name: "cannot fetch", err: fmt.Errorf("Load: %w", airplay.ErrCannotFetch),
			want: "The receiver could not load the media from this computer. Check that a firewall is not blocking Go2TV."},
		{name: "start timeout", err: fmt.Errorf("Load: %w", fmt.Errorf("WaitStarted: %w: %w after 20s", airplay.ErrCouldNotPlay, airplay.ErrStartTimeout)),
			want: "The receiver could not play this media. Enable Transcode and try again."},
		// Transcode was tried: never tell the user to enable it.
		{name: "refused transcoded with receiver code", err: fmt.Errorf("airplayStartItem: %w", airplayRefusedError(fmt.Errorf("Load: %w (%w)", airplay.ErrCouldNotPlay, &airplay.ReceiverError{Code: -12911}), true)),
			want: "The receiver could not play this media. Restart the receiver and try again, or try another file. Receiver error: -12911."},
		{name: "unreachable media keeps the firewall hint when transcoded", err: airplayRefusedError(fmt.Errorf("Load: %w", airplay.ErrCannotFetch), true),
			want: "The receiver could not load the media from this computer. Check that a firewall is not blocking Go2TV."},
		{name: "image without ffmpeg", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrImageNeedsFFmpeg),
			want: "AirPlay needs FFmpeg to show images. Install it or set its path in Settings."},
		{name: "ffmpeg required", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrFFmpegRequired),
			want: "This media needs FFmpeg to play over AirPlay. Install it or set its path in Settings."},
		// Speaker failures must not send the user to Transcode or the generic FFmpeg hint.
		{name: "speaker without ffmpeg", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrSpeakerNeedsFFmpeg),
			want: "AirPlay speakers need FFmpeg to play audio. Install it or set its path in Settings."},
		{name: "speaker decode failure", err: fmt.Errorf("Load: %w", fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrAudioSource)),
			want: "This audio could not be decoded for the AirPlay speaker."},
		{name: "PTP unavailable", err: fmt.Errorf("Load: %w", fmt.Errorf("DialAudio: %w, on this platform", airplay.ErrNeedsPTP)),
			want: "This speaker needs PTP timing, which Go2TV cannot provide on this device or network."},
		// The ports message must win over the generic PTP one it wraps.
		{name: "PTP ports taken", err: fmt.Errorf("Connect: %w", fmt.Errorf("usePTP: %w: bind: address already in use", airplay.ErrPTPPorts)),
			want: "This speaker needs PTP timing on UDP ports 319 and 320, which Go2TV could not open. Quit other AirPlay apps that use them, such as shairport-sync or OwnTone." + airplayPTPPortsHint()},
		{name: "PTP speaker silent", err: fmt.Errorf("Load: %w", fmt.Errorf("WaitStarted: %w", airplay.ErrNoPTPReply)),
			want: "The speaker did not answer PTP timing. Check that a firewall allows UDP ports 319 and 320."},
		// Silent on NTP too: a firewall may drop the speaker's NTP timing.
		{name: "silent on NTP and PTP", err: fmt.Errorf("Load: WaitStarted: %w (before PTP: %w)", airplay.ErrNoPTPReply, fmt.Errorf("awaitNTP: %w: %w", airplay.ErrNeedsPTP, airplay.ErrNoNTPRequest)),
			want: "The speaker did not answer PTP timing. Check that a firewall allows UDP ports 319 and 320. It also never asked for NTP timing: if it does not need PTP, check that a firewall allows UDP from the speaker."},
		// A non-Apple receiver's 400 is no accept prompt: never "accept it there".
		{name: "setup refused", err: fmt.Errorf("Connect: %w", fmt.Errorf("setupRequest: %w: status 400", airplay.ErrSetupRefused)),
			want: "The receiver refused the AirPlay session. It may not support this kind of stream, such as video on a speaker."},
		{name: "volume", err: fmt.Errorf("SetVolume: %w", airplaycast.ErrVolumeUnsupported),
			want: "This receiver does not allow volume control over AirPlay."},
		{name: "receiver closed", err: fmt.Errorf("GetStatus: %w", airplay.ErrReceiverClosed),
			want: "The connection to the AirPlay receiver was lost."},
		{name: "connection lost", err: fmt.Errorf("Seek: %w", airplay.ErrConnectionLost),
			want: "The connection to the AirPlay receiver was lost."},
		{name: "unknown keeps its text", err: errors.New("listen tcp: address in use"), want: "listen tcp: address in use"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := airplayErrorMessage(tc.err); got != tc.want {
				t.Fatalf("airplayErrorMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAirPlayUserError(t *testing.T) {
	tt := []struct {
		name    string
		err     error
		silent  bool
		wantIs  error
		wantMsg string
	}{
		{name: "pairing dialog closed", err: fmt.Errorf("connectAirPlayForAction: %w", fmt.Errorf("runAirPlayPairing: %w", context.Canceled)), silent: true},
		{name: "cannot fetch keeps cause", err: fmt.Errorf("Load: %w", airplay.ErrCannotFetch), wantIs: airplay.ErrCannotFetch,
			wantMsg: "The receiver could not load the media from this computer. Check that a firewall is not blocking Go2TV."},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got := airplayUserError(tc.err)
			if tc.silent {
				if got != nil {
					t.Fatalf("airplayUserError() = %v, want nil", got)
				}
				return
			}
			if got == nil || got.Error() != tc.wantMsg || !errors.Is(got, tc.wantIs) {
				t.Fatalf("airplayUserError() = %v, want %q wrapping %v", got, tc.wantMsg, tc.wantIs)
			}
		})
	}
}

// AirPlay strings must be translated in every language file.
func TestAirPlayStringsTranslated(t *testing.T) {
	files := []string{
		"airplay_session.go", "airplay_pairing.go", "airplay_messages.go", "subtitle_settings.go",
		"airplay_play.go", "airplay_watch.go", "airplay_compatibility.go",
		"settings.go", "settings_mobile.go", "playback_readiness.go", "playback_readiness_mobile.go", "subtitles.go",
		"error_messages.go",
	}
	keys := map[string]bool{"AirPlay": true} // device badge: lang.L(deviceType)
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "L" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "lang" {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				key, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
				}
				keys[key] = true
			}
			return true
		})
	}
	if len(keys) < 10 {
		t.Fatalf("found only %d lang.L keys; parser broken?", len(keys))
	}
	var enKeys []string
	for _, code := range []string{"en", "es", "pl", "zh", "zh_Hans", "zh_Hant"} {
		t.Run(code, func(t *testing.T) {
			raw, err := os.ReadFile("translations/" + code + ".json")
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			table := map[string]string{}
			if err := json.Unmarshal(raw, &table); err != nil {
				t.Fatalf("invalid JSON: %v", err)
			}
			for key := range keys {
				if table[key] == "" {
					t.Fatalf("missing translation for %q", key)
				}
			}
			got := slices.Sorted(maps.Keys(table))
			if enKeys == nil {
				enKeys = got
				return
			}
			if !slices.Equal(got, enKeys) {
				t.Fatalf("%s.json keys differ from en.json", code)
			}
		})
	}
}
