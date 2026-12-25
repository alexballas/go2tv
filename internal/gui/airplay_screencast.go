//go:build !(android || ios)

package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/utils"
	"go2tv.app/screencast/hls"
)

// airplayScreencastSource is the desktop capture behind an AirPlay
// screencast (*hls.Session): live H.264/AAC HLS written into Dir.
type airplayScreencastSource interface {
	screencastSession
	Dir() string
}

// startAirPlayScreencastHLS starts the desktop capture; a test seam.
var startAirPlayScreencastHLS = func(ffmpeg string, log io.Writer) (airplayScreencastSource, error) {
	s, err := hls.Start(&hls.Options{
		FFmpegPath:         ffmpeg,
		IncludeAudio:       hls.BoolEnv("GO2TV_SCREENCAST_AUDIO", true),
		HLSDeleteThreshold: hls.IntEnvClamped("GO2TV_SCREENCAST_HLS_DELETE_THRESHOLD", 24, 1, 120),
		TempDirPrefix:      "go2tv-screencast-",
		LogOutput:          log,
		DebugCommand:       hls.BoolEnv("GO2TV_FFMPEG_DEBUG", false),
	})
	if err != nil {
		return nil, fmt.Errorf("startAirPlayScreencastHLS: %w", screencastStartError(err))
	}
	return s, nil
}

// airplayScreencastJob adapts a capture to airplaymedia.Job. It is the
// capture's only reader of Done.
type airplayScreencastJob struct {
	screen *FyneScreen
	src    airplayScreencastSource
	handle *airplayScreencastHandle
	done   chan struct{}
	// err is why the capture ended; set before done closes.
	err error
	// closed: go2tv stopped the capture (Close).
	closed    atomic.Bool
	closeOnce sync.Once
}

// airplayScreencastHandle publishes a job as the screencast session, so
// stopScreencastSession (Cast Desktop unticked, another screencast,
// shutdown) stops it through Close: a stop by go2tv, not a failure.
type airplayScreencastHandle struct{ j *airplayScreencastJob }

func (h *airplayScreencastHandle) Close() error { return h.j.Close() }

// Done is nil: Close already waits for FFmpeg.
func (h *airplayScreencastHandle) Done() <-chan error      { return nil }
func (h *airplayScreencastHandle) StderrTail(n int) string { return h.j.src.StderrTail(n) }

// newAirPlayScreencastJob wraps src and publishes it as the screencast
// session.
func newAirPlayScreencastJob(screen *FyneScreen, src airplayScreencastSource) *airplayScreencastJob {
	j := &airplayScreencastJob{screen: screen, src: src, done: make(chan struct{})}
	j.handle = &airplayScreencastHandle{j: j}
	screen.screencastMu.Lock()
	screen.screencastSession = j.handle
	screen.screencastMu.Unlock()
	go func() {
		err, ok := <-src.Done()
		switch {
		case ok && err != nil:
			j.err = airplayCaptureError{fmt.Errorf("screencast ffmpeg stopped: %w: %s", err, src.StderrTail(300))}
		default:
			j.err = airplayCaptureError{errors.New(lang.L("screencast stream stopped unexpectedly"))}
		}
		close(j.done)
	}()
	return j
}

func (j *airplayScreencastJob) Dir() string                 { return j.src.Dir() }
func (j *airplayScreencastJob) Playlist() string            { return "playlist.m3u8" }
func (j *airplayScreencastJob) HDR() bool                   { return false }
func (j *airplayScreencastJob) Ready(context.Context) error { return nil }
func (j *airplayScreencastJob) Done() <-chan struct{}       { return j.done }
func (j *airplayScreencastJob) Complete() bool              { return false }
func (j *airplayScreencastJob) Subtitles() bool             { return false }
func (j *airplayScreencastJob) Origin() float64             { return 0 }

// Err is nil while capturing, utils.ErrHLSJobClosed after Close, else why
// the capture died.
func (j *airplayScreencastJob) Err() error {
	select {
	case <-j.done:
	default:
		return nil
	}
	if j.closed.Load() {
		return utils.ErrHLSJobClosed
	}
	return j.err
}

// Close stops the capture, waiting at most screencastStopGrace for FFmpeg.
func (j *airplayScreencastJob) Close() error {
	j.closeOnce.Do(func() {
		j.closed.Store(true)
		j.screen.screencastMu.Lock()
		if j.screen.screencastSession == j.handle {
			j.screen.screencastSession = nil
		}
		j.screen.screencastMu.Unlock()
		_ = j.src.Close()
		select {
		case <-j.done:
		case <-time.After(screencastStopGrace):
		}
	})
	return nil
}

// airplayScreencastPrepare starts the desktop capture as live HLS. The
// capture ignores ctx while starting; a cancelled start is cleaned up.
func airplayScreencastPrepare(ctx context.Context, screen *FyneScreen, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	// One capture at a time: a Chromecast or DLNA one may still run.
	stopScreencastSession(screen)
	src, err := startAirPlayScreencastHLS(req.FFmpegPath, req.LogOutput)
	if err != nil {
		return nil, fmt.Errorf("airplayScreencastPrepare: %w", err)
	}
	p := airplaymedia.LiveHLS(newAirPlayScreencastJob(screen, src), "Desktop capture")
	if err := ctx.Err(); err != nil {
		p.Cleanup()
		return nil, fmt.Errorf("airplayScreencastPrepare: %w", err)
	}
	return p, nil
}

// airplayBeginScreencast marks actionID, a starting cast, as a screencast.
func airplayBeginScreencast(screen *FyneScreen, actionID uint64) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	rt.screencastAction = actionID
	rt.mu.Unlock()
}

// stopAirPlayScreencast stops an AirPlay screencast, starting or playing:
// unticking Cast Desktop must end the cast, not leave the receiver on a
// dead stream or start casting the desktop anyway.
func stopAirPlayScreencast(screen *FyneScreen) {
	media, _ := screen.currentAirPlayMedia()
	rt := airplayRT(screen)
	rt.mu.Lock()
	starting := rt.startupAction != 0 && rt.startupAction == rt.screencastAction
	rt.mu.Unlock()
	if starting || airplayScreencastMedia(media) {
		stopAction(screen)
	}
}

func airplayScreencastMedia(media *airplaymedia.Prepared) bool {
	if media == nil {
		return false
	}
	_, ok := media.Job.(*airplayScreencastJob)
	return ok
}

// airplayJobDied unticks Cast Desktop once the capture of media died, as
// monitorScreencastFFmpeg does for Chromecast and DLNA.
func airplayJobDied(screen *FyneScreen, media *airplaymedia.Prepared) {
	if !airplayScreencastMedia(media) {
		return
	}
	fyne.Do(func() {
		if screen.ScreencastCheckBox != nil && screen.ScreencastCheckBox.Checked {
			screen.ScreencastCheckBox.SetChecked(false)
		}
	})
}
