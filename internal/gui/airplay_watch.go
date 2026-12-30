package gui

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alexballas/refyne/v2"
	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/utils"
)

const (
	// airplayLostPolls is the consecutive GetStatus failure count before the
	// receiver counts as gone.
	airplayLostPolls = 3
	// airplayEndWindow treats a session lost this close to the end as
	// finished.
	airplayEndWindow = 5.0
	// airplayPollTimeout bounds one GetStatus.
	airplayPollTimeout = 5 * time.Second
)

type airplayWatchAction int

const (
	airplayWatchNone airplayWatchAction = iota
	// airplayWatchProgress: playing; update position.
	airplayWatchProgress
	airplayWatchPaused
	// airplayWatchFinished: the item played to its end (reported once).
	airplayWatchFinished
	// airplayWatchFailed: the receiver could not play the item.
	airplayWatchFailed
	// airplayWatchLost: the receiver stopped answering.
	airplayWatchLost
	// airplayWatchStopped: the item was stopped on the receiver.
	airplayWatchStopped
	// airplayWatchStale: another item replaced this one; stop watching.
	airplayWatchStale
)

// airplayWatchState is what the watcher remembers between polls.
type airplayWatchState struct {
	// itemID is the client generation of the watched item.
	itemID uint64
	// image items never finish: a still is shown until skipped.
	image        bool
	started      bool
	finished     bool
	startupTicks int
	errs         int
	// Last receiver position and duration, for the lost-near-end check.
	pos, dur float64
}

// airplayWatchStep folds one poll into st. transcoding means the HLS job is
// still producing the item.
func airplayWatchStep(st airplayWatchState, s airplaycast.Status, err error, transcoding bool) (airplayWatchState, airplayWatchAction) {
	if st.finished {
		return st, airplayWatchNone
	}
	if err != nil {
		st.errs++
		switch {
		case st.errs < airplayLostPolls:
			return st, airplayWatchNone
		case st.started && !st.image && st.dur > 0 && st.pos >= st.dur-airplayEndWindow:
			st.finished = true
			return st, airplayWatchFinished
		}
		return st, airplayWatchLost
	}
	st.errs = 0
	if st.itemID != 0 && s.ItemID != st.itemID {
		return st, airplayWatchStale
	}
	switch s.PlayerState {
	case airplaycast.StatePlaying:
		st.started, st.startupTicks = true, 0
		st.pos, st.dur = s.Current, s.Duration
		return st, airplayWatchProgress
	case airplaycast.StatePaused:
		st.started, st.startupTicks = true, 0
		st.pos, st.dur = s.Current, s.Duration
		return st, airplayWatchPaused
	case airplaycast.StateIdle:
		switch s.IdleReason {
		case airplaycast.IdleFinished:
			if st.image {
				return st, airplayWatchNone
			}
			st.finished = true
			return st, airplayWatchFinished
		case airplaycast.IdleError:
			return st, airplayWatchFailed
		}
		return st, airplayWatchStopped
	}
	// Loading (also mid-play rebuffering).
	if st.started {
		return st, airplayWatchNone
	}
	if transcoding {
		st.startupTicks = 0
		return st, airplayWatchNone
	}
	st.startupTicks++
	if st.startupTicks >= playback.AirPlayStartupTicks {
		return st, airplayWatchFailed
	}
	return st, airplayWatchNone
}

// airplayStatusWatcher polls client for the item of actionID and drives the
// UI until the item ends or another action takes over.
func airplayStatusWatcher(screen *FyneScreen, actionID uint64, client *airplaycast.Client) {
	media, image := screen.currentAirPlayMedia()
	if media == nil {
		return
	}
	st := airplayWatchState{itemID: client.ItemID(), image: image}
	if _, duration, seekable := airplayTimeline(media, airplaycast.Status{}); duration > 0 {
		// The receiver reports a duration once it plays, seconds later
		// (speakers after their buffer): the slider seeks meanwhile.
		fyne.Do(func() {
			if screen.SlideBar != nil {
				screen.SlideBar.setAirPlayDuration(client, actionID, duration, seekable)
			}
			if screen.EndPos != nil && screen.isChromecastActionCurrent(actionID) {
				screen.EndPos.Set(utils.SecondsToClockTime(int(duration)))
			}
		})
	}
	// shownMuted is the last mute state polled; nil before the first.
	var shownMuted *bool
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		if jobErr := airplayJobFailure(media); jobErr != nil {
			airplayEndItem(screen, actionID, client, airplayWatchFailed, jobErr)
			airplayJobDied(screen, media)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), airplayPollTimeout)
		status, err := client.GetStatus(ctx)
		cancel()
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		var act airplayWatchAction
		st, act = airplayWatchStep(st, status, err, media.JobRunning())
		switch act {
		case airplayWatchNone:
		case airplayWatchProgress, airplayWatchPaused:
			// The receiver may start muted (left so by an earlier session).
			if muted := status.Muted; shownMuted == nil || *shownMuted != muted {
				shownMuted = &muted
				airplayShowMuted(screen, muted)
			}
			airplayShowProgress(screen, actionID, client, media, status, act)
		case airplayWatchStale:
			return
		default:
			switch {
			case act != airplayWatchFailed || err != nil:
			case media.Speaker:
				// Speakers play what go2tv decodes: FFmpeg failed.
				err = airplay.ErrAudioSource
			default:
				err = airplayRefusedError(airplay.ErrCouldNotPlay, media.Transcoded())
			}
			airplayEndItem(screen, actionID, client, act, err)
			return
		}
	}
}

// airplayCaptureError is a desktop capture failure, shown as is.
type airplayCaptureError struct{ error }

func (e airplayCaptureError) Unwrap() error { return e.error }

// airplayJobFailure is the error of an HLS job that died mid-item.
func airplayJobFailure(p *airplaymedia.Prepared) error {
	if p.Job == nil {
		return nil
	}
	err := p.Job.Err()
	var capture airplayCaptureError
	switch {
	case err == nil || errors.Is(err, utils.ErrHLSJobClosed):
		return nil
	case errors.As(err, &capture):
		return err
	}
	return fmt.Errorf("video transcode: %w", err)
}

// airplayShowProgress mirrors a PLAYING or PAUSED poll onto the UI.
func airplayShowProgress(screen *FyneScreen, actionID uint64, client *airplaycast.Client, media *airplaymedia.Prepared, s airplaycast.Status, act airplayWatchAction) {
	switch {
	case act == airplayWatchPaused && screen.getScreenState() != "Paused":
		if screen.updateCastState(actionID, "Paused") {
			setPlayPauseView("Play", screen)
		}
	case act == airplayWatchProgress && screen.getScreenState() != "Playing":
		if screen.updateCastState(actionID, "Playing") {
			setPlayPauseView("Pause", screen)
		}
	}
	current, duration, seekable := airplayTimeline(media, s)
	fyne.Do(func() {
		if screen.SlideBar != nil {
			screen.SlideBar.setAirPlayDuration(client, actionID, duration, seekable)
		}
	})
	if duration <= 0 || screen.sliderActive {
		return
	}
	shown := min(current, duration)
	fyne.Do(func() {
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		if screen.SlideBar != nil {
			screen.SlideBar.SetValue(shown / duration * screen.SlideBar.Max)
		}
		if screen.CurrentPos != nil {
			screen.CurrentPos.Set(utils.SecondsToClockTime(int(shown)))
		}
		if screen.EndPos != nil {
			screen.EndPos.Set(utils.SecondsToClockTime(int(duration)))
		}
		screen.refreshMPRISProgress()
	})
	screen.persistResumeProgress(int(shown), duration, false)
}

// airplayTimeline is the source position and duration of a poll. HLS
// restarts begin at media.Offset; the receiver reports no duration while
// an EVENT playlist grows (ffprobe's wins) and a bogus one for live streams.
// Images have none: the still clip's length means nothing to the user.
func airplayTimeline(media *airplaymedia.Prepared, s airplaycast.Status) (current, duration float64, seekable bool) {
	current = media.Offset + s.Current
	if media.Live || s.Live || media.Image {
		return current, 0, false
	}
	duration = s.Duration
	if media.Duration > 0 {
		duration = media.Duration
	}
	return current, duration, media.Seekable && duration > 0
}

// airplayEndItem ends the watched item: act is Finished, Failed, Lost or
// Stopped. Finished runs Fini once, after the media and server are freed.
func airplayEndItem(screen *FyneScreen, actionID uint64, client *airplaycast.Client, act airplayWatchAction, err error) {
	if !screen.isChromecastActionCurrent(actionID) {
		return
	}
	switch act {
	case airplayWatchFinished:
		airplayReleaseItem(screen)
		if !screen.isChromecastActionCurrent(actionID) {
			return
		}
		screen.Fini()
		if !airplayContinuesAfterFinish(screen) {
			// Without a next item the receiver would sit on the last frame
			// and stay busy for other senders. A speaker plays out its
			// last buffered seconds first.
			if client != nil {
				_ = client.Finish()
			}
			airplayShowMuted(screen, false)
			startAfreshPlayButton(screen)
		}
		return
	case airplayWatchLost:
		screen.dropAirPlayClient(client)
		switch {
		case err == nil:
			err = airplay.ErrConnectionLost
		case !errors.Is(err, airplay.ErrConnectionLost):
			err = fmt.Errorf("%w: %w", airplay.ErrConnectionLost, err)
		}
	case airplayWatchFailed:
		if err == nil {
			err = airplay.ErrCouldNotPlay
		}
		// An unplayable item stays loading on the receiver until the session
		// ends.
		if client != nil {
			_ = client.Stop()
		}
	case airplayWatchStopped:
		err = nil
	}
	airplayReleaseItem(screen)
	if err != nil {
		screen.showPlaybackError(airplayUserError(err))
	}
	airplayShowMuted(screen, false)
	startAfreshPlayButton(screen)
}

// setAirPlayDuration records the seekable timeline of an AirPlay item and
// refreshes the slider. Called on the UI thread by the watcher.
func (t *tappedSlider) setAirPlayDuration(client *airplaycast.Client, actionID uint64, duration float64, seekable bool) {
	if t.screen == nil || !t.screen.isChromecastActionCurrent(actionID) {
		return
	}
	rt := airplayRT(t.screen)
	rt.mu.Lock()
	rt.progClient, rt.progAction = client, actionID
	rt.duration, rt.seekable = duration, seekable
	rt.mu.Unlock()
	t.Enable()
}

// airplaySeekDuration is the slider timeline of the playing AirPlay cast:
// owned is false without one; ok when it can be seeked.
func (s *FyneScreen) airplaySeekDuration() (duration float64, ok, owned bool) {
	client := s.activeAirPlayClient()
	if client == nil {
		return 0, false, false
	}
	rt := airplayRT(s)
	rt.mu.Lock()
	progClient, action, seekable := rt.progClient, rt.progAction, rt.seekable
	duration = rt.duration
	rt.mu.Unlock()
	ok = progClient == client && s.isChromecastActionCurrent(action) && seekable && duration > 0
	return duration, ok, true
}

// airplayOwnsProgress reports an AirPlay cast whose watcher drives the
// slider (sliderUpdate must leave it alone).
func (s *FyneScreen) airplayOwnsProgress() bool {
	s.airplayMu.Lock()
	defer s.airplayMu.Unlock()
	return s.airplayMedia != nil
}
