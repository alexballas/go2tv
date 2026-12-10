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

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaymedia"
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
		{name: "image without ffmpeg", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrImageNeedsFFmpeg),
			want: "AirPlay needs FFmpeg to show images. Install it or set its path in Settings."},
		{name: "ffmpeg required", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrFFmpegRequired),
			want: "This media needs FFmpeg to play over AirPlay. Install it or set its path in Settings."},
		// Speaker failures must not send the user to Transcode or the generic FFmpeg hint.
		{name: "speaker without ffmpeg", err: fmt.Errorf("Prepare: %w", airplaymedia.ErrSpeakerNeedsFFmpeg),
			want: "AirPlay speakers need FFmpeg to play audio. Install it or set its path in Settings."},
		{name: "speaker decode failure", err: fmt.Errorf("Load: %w", fmt.Errorf("WaitStarted: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrAudioSource)),
			want: "This audio could not be decoded for the AirPlay speaker."},
		{name: "PTP-only speaker", err: fmt.Errorf("Load: %w", fmt.Errorf("WaitStarted: %w", airplay.ErrNeedsPTP)),
			want: "This speaker needs PTP timing, which Go2TV does not support."},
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
	for _, code := range []string{"en", "zh", "zh_Hans", "zh_Hant"} {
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
