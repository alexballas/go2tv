package gui

import (
	"context"
	"errors"
	fyne "github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/data/binding"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"
	"sync/atomic"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/playback"
)

func TestAirPlayWatchStep(t *testing.T) {
	const item = 7
	buffering := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StateBuffering}
	playing := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StatePlaying, Current: 10, Duration: 100}
	nearEnd := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StatePlaying, Current: 97, Duration: 100}
	finished := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StateIdle, IdleReason: airplaycast.IdleFinished}
	failed := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StateIdle, IdleReason: airplaycast.IdleError}
	stopped := airplaycast.Status{ItemID: item, PlayerState: airplaycast.StateIdle, IdleReason: airplaycast.IdleCancelled}
	lost := airplay.ErrConnectionLost

	type poll struct {
		s           airplaycast.Status
		err         error
		transcoding bool
		repeat      int
	}
	tt := []struct {
		name  string
		image bool
		polls []poll
		want  airplayWatchAction
	}{
		{name: "loading while the HLS job still produces is not a failure",
			polls: []poll{{s: buffering, transcoding: true, repeat: playback.AirPlayStartupTicks}}, want: airplayWatchNone},
		{name: "slow startup tolerates 25 loading polls",
			polls: []poll{{s: buffering, repeat: 25}}, want: airplayWatchNone},
		{name: "unplayable media fail at the startup limit",
			polls: []poll{{s: buffering, repeat: playback.AirPlayStartupTicks}}, want: airplayWatchFailed},
		{name: "rebuffering after start is not a failure",
			polls: []poll{{s: playing}, {s: buffering, repeat: 30}}, want: airplayWatchNone},
		{name: "another item replaced the watched one",
			polls: []poll{{s: airplaycast.Status{ItemID: item + 1, PlayerState: airplaycast.StatePlaying}}}, want: airplayWatchStale},
		{name: "finished is reported",
			polls: []poll{{s: playing}, {s: finished}}, want: airplayWatchFinished},
		{name: "finished is reported once",
			polls: []poll{{s: playing}, {s: finished}, {s: finished}}, want: airplayWatchNone},
		{name: "an image never finishes on its own", image: true,
			polls: []poll{{s: playing}, {s: finished}}, want: airplayWatchNone},
		{name: "receiver error fails the item",
			polls: []poll{{s: playing}, {s: failed}}, want: airplayWatchFailed},
		{name: "stopped on the receiver",
			polls: []poll{{s: playing}, {s: stopped}}, want: airplayWatchStopped},
		{name: "two failed polls are tolerated",
			polls: []poll{{s: playing}, {err: lost, repeat: airplayLostPolls - 1}}, want: airplayWatchNone},
		{name: "lost after three failed polls",
			polls: []poll{{s: playing}, {err: lost, repeat: airplayLostPolls}}, want: airplayWatchLost},
		{name: "lost at the very end counts as finished",
			polls: []poll{{s: nearEnd}, {err: lost, repeat: airplayLostPolls}}, want: airplayWatchFinished},
		{name: "a good poll resets the failure count",
			polls: []poll{{s: playing}, {err: lost, repeat: 2}, {s: playing}, {err: lost, repeat: 2}}, want: airplayWatchNone},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			st := airplayWatchState{itemID: item, image: tc.image}
			var got airplayWatchAction
			for i, p := range tc.polls {
				for range max(p.repeat, 1) {
					if got == airplayWatchFailed || got == airplayWatchLost {
						t.Fatalf("poll %d: watcher already ended with %d", i, got)
					}
					st, got = airplayWatchStep(st, p.s, p.err, p.transcoding)
				}
			}
			if got != tc.want {
				t.Fatalf("last action = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAirPlayTimeline(t *testing.T) {
	tt := []struct {
		name         string
		media        *airplaymedia.Prepared
		status       airplaycast.Status
		wantCurrent  float64
		wantDuration float64
		wantSeekable bool
	}{
		{name: "growing HLS takes ffprobe's duration and the restart offset",
			media:  &airplaymedia.Prepared{Form: airplaymedia.FormHLS, Offset: 598.5, Duration: 3600, Seekable: true},
			status: airplaycast.Status{Current: 1.5, Duration: 0},
			// The receiver reports 0 while the EVENT playlist grows.
			wantCurrent: 600, wantDuration: 3600, wantSeekable: true},
		{name: "direct file uses the receiver duration without ffprobe",
			media:       &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, Seekable: true},
			status:      airplaycast.Status{Current: 30, Duration: 120},
			wantCurrent: 30, wantDuration: 120, wantSeekable: true},
		{name: "live radio hides the bogus receiver duration",
			media:       &airplaymedia.Prepared{Form: airplaymedia.FormDirectURL, Live: true},
			status:      airplaycast.Status{Current: 42, Duration: 65000},
			wantCurrent: 42},
		{name: "image hides the still clip timeline",
			media:       &airplaymedia.Prepared{Form: airplaymedia.FormFile, Image: true, Duration: 30},
			status:      airplaycast.Status{Current: 12, Duration: 30},
			wantCurrent: 12},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			current, duration, seekable := airplayTimeline(tc.media, tc.status)
			if current != tc.wantCurrent || duration != tc.wantDuration || seekable != tc.wantSeekable {
				t.Fatalf("timeline = (%v, %v, %v), want (%v, %v, %v)",
					current, duration, seekable, tc.wantCurrent, tc.wantDuration, tc.wantSeekable)
			}
		})
	}
}

func TestAirPlaySeekPlan(t *testing.T) {
	hls := airplaySeekTarget{Form: airplaymedia.FormHLS, Seekable: true, Offset: 100, SeekableEnd: 60}
	tt := []struct {
		name      string
		target    airplaySeekTarget
		sec       int
		wantRoute airplaySeekRoute
		wantPos   int
	}{
		{name: "direct file seeks natively",
			target: airplaySeekTarget{Form: airplaymedia.FormDirectFile, Seekable: true}, sec: 1800,
			wantRoute: airplaySeekNative, wantPos: 1800},
		{name: "produced HLS range seeks natively relative to the origin",
			target: hls, sec: 150, wantRoute: airplaySeekNative, wantPos: 50},
		{name: "beyond the produced HLS range restarts",
			target: hls, sec: 1000, wantRoute: airplaySeekRestart},
		{name: "before the HLS origin restarts",
			target: hls, sec: 30, wantRoute: airplaySeekRestart},
		{name: "finished HLS restarts beyond the receiver range",
			target: airplaySeekTarget{Form: airplaymedia.FormHLS, Seekable: true, Complete: true, SeekableEnd: 5}, sec: 33,
			wantRoute: airplaySeekRestart},
		{name: "finished HLS seeks to the receiver end relative to the origin",
			target: airplaySeekTarget{Form: airplaymedia.FormHLS, Seekable: true, Complete: true, Offset: 30, SeekableEnd: 5}, sec: 35,
			wantRoute: airplaySeekNative, wantPos: 5},
		{name: "finished HLS seeks natively without a reported range",
			target: airplaySeekTarget{Form: airplaymedia.FormHLS, Seekable: true, Offset: 100, Complete: true}, sec: 1000,
			wantRoute: airplaySeekNative, wantPos: 900},
		{name: "live is refused",
			target: airplaySeekTarget{Form: airplaymedia.FormDirectURL, Seekable: true, Live: true}, sec: 10,
			wantRoute: airplaySeekRefused},
		{name: "unseekable media is refused",
			target: airplaySeekTarget{Form: airplaymedia.FormFile}, sec: 10,
			wantRoute: airplaySeekRefused},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			route, pos := airplaySeekPlan(tc.target, tc.sec)
			if route != tc.wantRoute || (route == airplaySeekNative && pos != tc.wantPos) {
				t.Fatalf("plan = (%d, %d), want (%d, %d)", route, pos, tc.wantRoute, tc.wantPos)
			}
		})
	}
}

func TestAirPlayVolumeNeedsActiveSession(t *testing.T) {
	screen := &FyneScreen{}
	tt := []struct {
		name string
		call func() error
	}{
		{name: "set", call: func() error { return airplaySetVolume(screen, 40) }},
		{name: "seek", call: func() error { return airplaySeek(screen, 10, screen.seekEpoch.Load()) }},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, errAirPlayNoSession) {
				t.Fatalf("err = %v, want errAirPlayNoSession", err)
			}
		})
	}
}

// volumeFakeAirPlaySession answers GET_PARAMETER volume with level or err
// and records the last level set.
type volumeFakeAirPlaySession struct {
	*fakeAirPlaySession
	level float64
	err   error
	set   atomic.Int64
}

func (s *volumeFakeAirPlaySession) ReadVolumeDB(context.Context) (float64, error) {
	return airplay.VolumeDB(s.level), s.err
}
func (s *volumeFakeAirPlaySession) SetVolume(_ context.Context, pct float64) error {
	s.set.Store(int64(pct))
	return nil
}

func TestAirPlayVolumeStepBase(t *testing.T) {
	device := devType{name: "Mac", addr: "http://192.0.2.10:7000", deviceType: devices.DeviceTypeAirPlay}
	tt := []struct {
		name string
		// setBefore is a level set on this client earlier, 0 = none.
		setBefore int
		receiver  float64
		readErr   error
		want      int
	}{
		{name: "steps from the level set on this client", setBefore: 80, receiver: 20, want: 85},
		{name: "a fresh client steps from the receiver level", receiver: 90, want: 95},
		{name: "unreadable level starts from the default", readErr: airplay.ErrVolumeUnsupported, want: airplayDefaultVolume + 5},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			sess := &volumeFakeAirPlaySession{fakeAirPlaySession: newFakeAirPlaySession(), level: tc.receiver, err: tc.readErr}
			client := airplaycast.New(airplaycast.Config{
				Addr: device.addr, PairingID: "psi", Mode: airplay.PairingTransient,
				Dial: func(context.Context, string, airplay.Auth, airplay.Options) (airplaycast.Session, error) {
					return sess, nil
				},
			})
			if err := client.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if tc.setBefore > 0 {
				if err := client.SetVolume(context.Background(), tc.setBefore); err != nil {
					t.Fatalf("SetVolume: %v", err)
				}
			}
			screen := &FyneScreen{State: "Playing", activeDevice: device}
			screen.airplayClient = client

			got, err := airplayAdjustVolume(screen, 5)
			if err != nil {
				t.Fatalf("airplayAdjustVolume: %v", err)
			}
			if got != tc.want || sess.set.Load() != int64(tc.want) {
				t.Fatalf("stepped to %d (receiver got %d), want %d", got, sess.set.Load(), tc.want)
			}
			if screen.airplayVolumeIsUnsupported() {
				t.Fatal("a failed level read disabled volume control")
			}
		})
	}
}

// The receiver reports a duration only once it plays, seconds after the
// start (a speaker after its buffer): the slider seeks with the prepared
// duration from the start, not after the first poll.
func TestAirPlayWatcherSeeksBeforeFirstPoll(t *testing.T) {
	app := test.NewApp()
	defer app.Quit()
	device := devType{name: "Pi Speaker", addr: "http://192.0.2.11:7000", deviceType: devices.DeviceTypeAirPlay, isAudioOnly: true}
	client, _ := connectedAirPlayClient(t, device.addr)
	screen := &FyneScreen{
		activeDevice:   device,
		selectedDevice: device,
		SlideBar:       &tappedSlider{Slider: widget.NewSlider(0, 100)},
		CurrentPos:     binding.NewString(),
		EndPos:         binding.NewString(),
		State:          "Playing",
	}
	screen.SlideBar.screen = screen
	screen.airplayClient = client
	screen.airplayMedia = &airplaymedia.Prepared{Form: airplaymedia.FormDirectFile, Speaker: true, Duration: 60, Seekable: true}
	actionID := screen.nextChromecastActionID()
	go airplayStatusWatcher(screen, actionID, client)
	// Ends the watcher at its next poll.
	defer screen.nextChromecastActionID()

	// The watcher sets both on the UI thread: wait for both, not the first.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		fyne.DoAndWait(func() {})
		duration, ok, _ := screen.airplaySeekDuration()
		end, _ := screen.EndPos.Get()
		if ok && duration == 60 && end == "00:01:00" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("before the first poll: timeline %v (seekable %v), end time %q; want 60 seekable, 00:01:00", duration, ok, end)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
