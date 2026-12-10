package airplaycast

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	Volume(ctx context.Context) (float64, error)
	Status() airplay.Status
	Info() airplay.ReceiverInfo
	Done() <-chan struct{}
	Err() error
	Close() error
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
	open  PCMOpener
	opts  airplay.AudioOptions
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

func (s *speaker) WaitStarted(ctx context.Context) error { return s.audio.WaitStarted(ctx) }
func (s *speaker) Pause(ctx context.Context) error       { return s.audio.Pause(ctx) }
func (s *speaker) Resume(ctx context.Context) error      { return s.audio.Resume(ctx) }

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
	opts.Start = d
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
func (s *speaker) Volume(ctx context.Context) (float64, error) { return s.audio.Volume(ctx) }

// SelectSubtitle does nothing: speakers have no subtitles.
func (s *speaker) SelectSubtitle(context.Context, int) error { return nil }

// PlaybackInfo is the local status: the sender paces the stream.
func (s *speaker) PlaybackInfo(context.Context) (airplay.Status, error) { return s.audio.Status(), nil }

func (s *speaker) Status() airplay.Status     { return s.audio.Status() }
func (s *speaker) Info() airplay.ReceiverInfo { return s.audio.Info() }
func (s *speaker) Done() <-chan struct{}      { return s.audio.Done() }
func (s *speaker) Err() error                 { return s.audio.Err() }
func (s *speaker) Close() error               { return s.audio.Close() }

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
	opts := airplay.AudioOptions{Start: req.Start, Duration: req.Duration, Live: req.Live}
	if req.Live {
		opts.Start = 0
	}
	c.played = true
	err := sp.load(ctx, open, opts)
	if err == nil {
		c.applyVolume(ctx, sp)
		err = sp.WaitStarted(ctx)
	}
	if err != nil {
		// The item may still start later (a slow source, a speaker that
		// never asked for timing): it must not play after Load failed.
		c.closeSessionLocked()
	}
	return err
}
