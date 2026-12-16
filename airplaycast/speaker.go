package airplaycast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/utils"
)

// AudioSession is the part of *airplay.AudioSession the client uses.
type AudioSession interface {
	Play(ctx context.Context, src io.ReadCloser, opts airplay.AudioOptions) error
	WaitStarted(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	SetVolume(ctx context.Context, pct float64) error
	ReadVolumeDB(ctx context.Context) (float64, error)
	Status() airplay.Status
	Info() airplay.ReceiverInfo
	Done() <-chan struct{}
	Err() error
	Close() error
	Finish() error
}

var _ AudioSession = (*airplay.AudioSession)(nil)

// AudioDialer opens a speaker session; airplay.DialAudio by default.
type AudioDialer func(ctx context.Context, addr string, auth airplay.Auth, opts airplay.Options) (AudioSession, error)

func dialAirPlayAudio(ctx context.Context, addr string, auth airplay.Auth, opts airplay.Options) (AudioSession, error) {
	s, err := airplay.DialAudio(ctx, addr, auth, opts)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// errSpeakerURL reports a URL queued on a speaker; Load streams audio.
var errSpeakerURL = errors.New("airplaycast: speakers take audio streams, not URLs")

// speaker is a Session over an AudioSession. It keeps the opener of the
// item so a seek reopens the audio at the target.
type speaker struct {
	audio AudioSession
	ptp   bool // timed with PTP
	// ntpSilent is why a PTP retry ran when the speaker never asked for NTP
	// timing: that can be a firewall, so PTP failures mention it.
	ntpSilent error
	open      PCMOpener
	opts      airplay.AudioOptions
}

// ptpSpeakers remembers for the process the speakers that played over PTP
// after refusing NTP, by speakerKey: their later sessions skip the NTP
// attempt. One that goes silent on PTP is forgotten.
var ptpSpeakers sync.Map

func (c *Client) speakerKey() string {
	if c.cfg.PairingID != "" {
		return "id:" + strings.ToLower(c.cfg.PairingID)
	}
	return "addr:" + c.addr
}

// ptpSilent holds speakers (by speakerKey) that announced PTP yet never
// answered it: their later sessions try NTP first again.
var ptpSilent sync.Map

// notePTP records how a PTP session's item started: played, the speaker
// needs PTP; silent, it may not (NTP timing lost on the way).
func (c *Client) notePTP(err error) {
	switch {
	case err == nil:
		ptpSpeakers.Store(c.speakerKey(), true)
		ptpSilent.Delete(c.speakerKey())
	case errors.Is(err, airplay.ErrNoPTPReply):
		ptpSpeakers.Delete(c.speakerKey())
		ptpSilent.Store(c.speakerKey(), true)
	}
}

// announcesPTP reports a speaker to time with PTP from the start.
func (c *Client) announcesPTP() bool {
	if _, silent := ptpSilent.Load(c.speakerKey()); silent {
		return false
	}
	return airplay.ReceiverInfo{Model: c.cfg.Model, Features: c.cfg.Features}.PrefersPTP()
}

// dialSpeaker opens an audio session timed with NTP, or with PTP when the
// speaker needs it: it announces PTP, refuses NTP now, or played over PTP
// before. airplay never reports an Apple speaker as needing PTP, so those
// stay on NTP.
func (c *Client) dialSpeaker(ctx context.Context, auth airplay.Auth) (Session, error) {
	dial := c.cfg.DialAudio
	if dial == nil {
		dial = dialAirPlayAudio
	}
	opts := c.options()
	_, known := ptpSpeakers.Load(c.speakerKey())
	announced := !known && c.announcesPTP()
	opts.PTP = known || announced
	audio, err := dial(ctx, c.addr, auth, opts)
	var portsErr error
	if err != nil && announced && errors.Is(err, airplay.ErrPTPPorts) && ctx.Err() == nil {
		// PTP cannot be served here (ports taken, or no capability): NTP
		// as before, which may still work.
		c.log.Info("airplay: speaker announces PTP but its ports are unavailable, trying NTP", "addr", c.addr, "error", err)
		portsErr, opts.PTP = err, false
		audio, err = dial(ctx, c.addr, auth, opts)
		if err != nil && errors.Is(err, airplay.ErrNeedsPTP) {
			// It needs PTP after all: the ports are the problem to report.
			return nil, portsErr
		}
	}
	var ntpSilent error
	if err != nil && !opts.PTP && errors.Is(err, airplay.ErrNeedsPTP) && ctx.Err() == nil {
		c.log.Info("airplay: speaker needs PTP timing, using PTP", "addr", c.addr, "error", err)
		if errors.Is(err, airplay.ErrNoNTPRequest) {
			ntpSilent = err
		}
		opts.PTP = true
		audio, err = dial(ctx, c.addr, auth, opts)
	}
	sp := &speaker{audio: audio, ptp: opts.PTP, ntpSilent: ntpSilent}
	if err != nil {
		return nil, sp.timingErr(err)
	}
	return sp, nil
}

// timingErr adds why NTP was skipped to a failure after a PTP retry.
func (s *speaker) timingErr(err error) error {
	if err == nil || s.ntpSilent == nil {
		return err
	}
	return fmt.Errorf("%w (before PTP: %w)", err, s.ntpSilent)
}

var _ Session = (*speaker)(nil)

// load opens the audio at opts.Start and streams it, replacing the item.
func (s *speaker) load(ctx context.Context, open PCMOpener, opts airplay.AudioOptions) error {
	// FFmpeg seeks whole seconds.
	opts.Start = max(opts.Start.Truncate(time.Second), 0)
	src, err := open(ctx, opts.Start)
	if err != nil {
		return fmt.Errorf("%w: %w: %w", airplay.ErrCouldNotPlay, airplay.ErrAudioSource, err)
	}
	if err := s.audio.Play(ctx, src, opts); err != nil {
		return err
	}
	s.open, s.opts = open, opts
	return nil
}

func (s *speaker) Play(context.Context, string, airplay.PlayOptions) error { return errSpeakerURL }

// Clear does nothing: load replaces the stream.
func (s *speaker) Clear(context.Context) error { return nil }

func (s *speaker) WaitStarted(ctx context.Context) error {
	return s.timingErr(s.audio.WaitStarted(ctx))
}
func (s *speaker) Pause(ctx context.Context) error  { return s.audio.Pause(ctx) }
func (s *speaker) Resume(ctx context.Context) error { return s.audio.Resume(ctx) }

// Seek reopens the audio at d (clamped to the media), keeping a pause.
func (s *speaker) Seek(ctx context.Context, d time.Duration) error {
	switch {
	case s.open == nil:
		return airplay.ErrNotPlaying
	case s.opts.Live:
		return airplay.ErrNotSeekable
	}
	if s.opts.Duration > 0 {
		d = min(d, s.opts.Duration)
	}
	paused := s.audio.Status().State == "paused"
	opts := s.opts
	// A seek replaces what plays, even the last samples of an ended item.
	opts.Start, opts.Append = d, false
	if err := s.load(ctx, s.open, opts); err != nil {
		return err
	}
	if paused {
		return s.audio.Pause(ctx)
	}
	return nil
}

func (s *speaker) SetVolume(ctx context.Context, pct float64) error {
	return s.audio.SetVolume(ctx, pct)
}
func (s *speaker) ReadVolumeDB(ctx context.Context) (float64, error) {
	return s.audio.ReadVolumeDB(ctx)
}

// SelectSubtitle does nothing: speakers have no subtitles.
func (s *speaker) SelectSubtitle(context.Context, int) error { return nil }

// PlaybackInfo is the local status: the sender paces the stream.
func (s *speaker) PlaybackInfo(context.Context) (airplay.Status, error) { return s.audio.Status(), nil }

func (s *speaker) Status() airplay.Status     { return s.audio.Status() }
func (s *speaker) Info() airplay.ReceiverInfo { return s.audio.Info() }
func (s *speaker) Done() <-chan struct{}      { return s.audio.Done() }
func (s *speaker) Err() error                 { return s.audio.Err() }
func (s *speaker) Close() error               { return s.audio.Close() }

// Finish lets the speaker play out what it buffered, then ends the session.
func (s *speaker) Finish() error { return s.audio.Finish() }

// urlPCM decodes rawURL with FFmpeg.
func (c *Client) urlPCM(rawURL string, track int) PCMOpener {
	return func(_ context.Context, start time.Duration) (io.ReadCloser, error) {
		if rawURL == "" {
			return nil, errors.New("no media URL")
		}
		ffmpeg, err := utils.ResolveFFmpegPath(c.cfg.FFmpegPath)
		if err != nil {
			return nil, err
		}
		return utils.OpenAudioPCM(rawURL, &utils.TranscodeOptions{
			FFmpegPath: ffmpeg, SeekSeconds: int(start / time.Second), AudioTrack: track,
		}), nil
	}
}

// loadSpeakerLocked streams req to the speaker, connecting first when
// needed. Unlike the play queue, one session plays every item.
func (c *Client) loadSpeakerLocked(ctx context.Context, req LoadRequest) error {
	if c.liveSession() == nil {
		if err := c.connectLocked(ctx); err != nil {
			return err
		}
	}
	sp, ok := c.liveSession().(*speaker)
	if !ok {
		return ErrNotConnected
	}
	open := req.PCM
	if open == nil {
		open = c.urlPCM(req.URL, req.AudioTrack)
	}
	// A new item follows one that ended right after its last sample.
	opts := airplay.AudioOptions{Start: req.Start, Duration: req.Duration, Live: req.Live, Append: true}
	if req.Live {
		opts.Start = 0
	}
	c.played = true
	err := sp.load(ctx, open, opts)
	if err == nil {
		c.applyVolume(ctx, sp)
		err = sp.WaitStarted(ctx)
	}
	if err == nil {
		c.readReceiverVolume(sp)
	}
	if sp.ptp {
		c.notePTP(err)
	}
	if err != nil {
		// The item may still start later (a slow source, a speaker that
		// never asked for timing): it must not play after Load failed.
		c.closeSessionLocked()
	}
	return err
}
