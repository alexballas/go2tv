// Command airplay-cast pairs with an AirPlay 2 receiver and plays a URL on it.
// It is a development tool and live test harness for the airplay package.
//
//	airplay-cast -addr HOST probe
//	airplay-cast -addr HOST pair
//	airplay-cast -addr HOST -creds CREDS play URL
//	airplay-cast -addr HOST -transient play URL
//
// Play flags: -mediatype auto|file|streaming, -live, -start D, -volume N
// (0..100, applied once playing), -subtitle N (HLS subtitle rendition),
// -replace URL2 (after -replace-after: close, redial, play URL2).
//
// While playing, stdin accepts: p (pause), r (resume), s SECONDS (seek),
// i (playback info), t ID (subtitle rendition, -1 hides), v PCT (volume
// 0..100), g (read volume), q (quit).
//
// -audio streams the play argument (any file or URL FFmpeg reads) as
// speaker audio (airplay.AudioSession) instead of queueing a URL. It works
// on any AirPlay 2 receiver that takes audio streams, Macs included, and
// takes -start, -volume, -live and the commands above except t. -ptp times
// the speaker with PTP (UDP 319 and 320) instead of NTP.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v2/utils"

	"go2tv.app/go2tv/v2/airplay"
)

type playConfig struct {
	addr, name    string
	auth          airplay.Auth
	url, replace  string
	replaceAfter  time.Duration
	po            airplay.PlayOptions
	volume        float64
	subtitle      int
	acceptTimeout time.Duration
	startTimeout  time.Duration
	ptp           bool
	log           *slog.Logger
}

func main() {
	addr := flag.String("addr", "", "receiver host or host:port")
	creds := flag.String("creds", "", "credentials from the pair command")
	transient := flag.Bool("transient", false, "use PIN-less transient pairing instead of -creds")
	name := flag.String("name", "go2tv", "sender name shown by the receiver")
	live := flag.Bool("live", false, "endless stream: no seek, receiver duration ignored")
	mediaType := flag.String("mediatype", "auto", "queue as auto, file or streaming")
	start := flag.Duration("start", 0, "start position")
	volume := flag.Float64("volume", -1, "volume 0..100 to set once playing (-1 leaves it)")
	subtitle := flag.Int("subtitle", -1, "HLS subtitle rendition to show (-1 none)")
	replace := flag.String("replace", "", "second URL: after -replace-after, close, redial and play it")
	replaceAfter := flag.Duration("replace-after", 10*time.Second, "how long the first item plays before -replace")
	acceptTimeout := flag.Duration("accept-timeout", airplay.DefaultAcceptTimeout, "max wait for the receiver's accept prompt")
	startTimeout := flag.Duration("start-timeout", airplay.DefaultStartTimeout, "max wait for playback to start")
	debug := flag.Bool("debug", false, "debug logging")
	audio := flag.Bool("audio", false, "stream the play argument as speaker audio decoded by FFmpeg")
	ptp := flag.Bool("ptp", false, "with -audio: time the speaker with PTP instead of NTP")
	flag.Parse()

	if *addr == "" || flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	var err error
	switch flag.Arg(0) {
	case "probe":
		err = probe(*addr)
	case "pair":
		err = pair(*addr, *name)
	case "play":
		if flag.NArg() < 2 {
			err = errors.New("play needs a URL")
			break
		}
		cfg := playConfig{
			addr: *addr, name: *name, url: flag.Arg(1),
			replace: *replace, replaceAfter: *replaceAfter,
			volume: *volume, subtitle: *subtitle,
			acceptTimeout: *acceptTimeout, startTimeout: *startTimeout, ptp: *ptp, log: log,
			po: airplay.PlayOptions{Start: *start, Live: *live},
		}
		if cfg.po.MediaType, err = parseMediaType(*mediaType); err != nil {
			break
		}
		if cfg.auth, err = parseAuth(*creds, *transient); err != nil {
			break
		}
		if *audio {
			err = playAudio(cfg)
			break
		}
		err = play(cfg)
	default:
		err = fmt.Errorf("unknown command %q", flag.Arg(0))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func parseMediaType(s string) (airplay.MediaType, error) {
	switch s {
	case "auto", "":
		return airplay.MediaTypeAuto, nil
	case "file":
		return airplay.MediaTypeFile, nil
	case "streaming":
		return airplay.MediaTypeStreaming, nil
	}
	return 0, fmt.Errorf("unknown -mediatype %q", s)
}

func parseAuth(creds string, transient bool) (airplay.Auth, error) {
	switch {
	case creds != "":
		cr, err := airplay.ParseCredentials(creds)
		if err != nil {
			return airplay.Auth{}, err
		}
		return airplay.Auth{Creds: &cr}, nil
	case transient:
		return airplay.Auth{Transient: true, Password: os.Getenv("AIRPLAY_PASSWORD")}, nil
	}
	return airplay.Auth{}, errors.New("play needs -creds or -transient")
}

func probe(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := airplay.Probe(ctx, addr)
	if err != nil {
		return err
	}
	fmt.Printf("name=%q model=%s deviceid=%s pairingid=%s family=%s pairing=%s flags=%#x features=%#x,%#x\n",
		info.Name, info.Model, info.DeviceID, info.PairingID, info.Family(), info.PairingMode(),
		info.StatusFlags, info.Features[0], info.Features[1])
	return nil
}

func pair(addr, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	fmt.Fprintln(os.Stderr, "requesting PIN (accept the request on the receiver if asked)...")
	p, err := airplay.StartPairing(ctx, addr)
	if err != nil {
		return err
	}
	p.Name = name
	fmt.Fprint(os.Stderr, "PIN shown on receiver: ")
	pin, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		p.Close()
		return err
	}
	cr, err := p.Finish(ctx, strings.TrimSpace(pin))
	if err != nil {
		return err
	}
	fmt.Println(cr.String())
	return nil
}

// dial connects and reports how long setup took and whether the receiver
// held it behind its accept prompt.
func dial(cfg playConfig) (*airplay.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cfg.acceptTimeout+30*time.Second)
	defer cancel()
	began := time.Now()
	var prompted atomic.Bool
	s, err := airplay.Dial(ctx, cfg.addr, cfg.auth, airplay.Options{
		Name:           cfg.name,
		Logger:         cfg.log,
		AcceptTimeout:  cfg.acceptTimeout,
		StartTimeout:   cfg.startTimeout,
		OnAcceptPrompt: func() { prompted.Store(true); fmt.Println("waiting: accept the AirPlay request on the receiver") },
		OnStatus: func(st airplay.Status) {
			fmt.Printf("status: item=%.8s %s %s pos=%s dur=%s rate=%g seek=%s..%s started=%t buffering=%t live=%t failed=%t err=%d %s\n",
				st.ItemID, st.State, st.Reason, st.Position, st.Duration, st.Rate, st.Seekable.Start, st.Seekable.End,
				st.Started, st.Buffering, st.Live, st.Failed, st.ErrorCode, st.ErrorDomain)
		},
	})
	if err != nil {
		return nil, err
	}
	info := s.Info()
	fmt.Printf("connected in %s (accept prompt: %t) model=%s family=%s\n",
		time.Since(began).Round(time.Millisecond), prompted.Load(), info.Model, info.Family())
	return s, nil
}

// start plays url and waits for the receiver's verdict, then applies
// -subtitle and -volume.
func start(cfg playConfig, s *airplay.Session, url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cfg.startTimeout+30*time.Second)
	defer cancel()
	if err := s.Play(ctx, url, cfg.po); err != nil {
		return err
	}
	began := time.Now()
	if err := s.WaitStarted(ctx); err != nil {
		return err
	}
	fmt.Printf("playing after %s\n", time.Since(began).Round(time.Millisecond))
	if cfg.subtitle >= 0 {
		// macOS drops a selection sent before the item started.
		if err := s.SelectSubtitle(ctx, cfg.subtitle); err != nil {
			fmt.Println("subtitle error:", err)
		}
	}
	if cfg.volume >= 0 {
		if err := s.SetVolume(ctx, cfg.volume); err != nil {
			fmt.Println("volume error:", err)
		} else if v, err := s.Volume(ctx); err != nil {
			fmt.Println("volume read error:", err)
		} else {
			fmt.Printf("volume set %g, receiver reports %.1f\n", cfg.volume, v)
		}
	}
	return nil
}

func play(cfg playConfig) error {
	s, err := dial(cfg)
	if err != nil {
		return err
	}
	defer func() { s.Close() }()
	if err := start(cfg, s, cfg.url); err != nil {
		return err
	}

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	var replaceAt <-chan time.Time
	if cfg.replace != "" {
		replaceAt = time.After(cfg.replaceAfter)
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-s.Done():
			return s.Err()
		case <-replaceAt:
			replaceAt = nil
			fmt.Println("replacing: close, redial, play", cfg.replace)
			s.Close()
			if s, err = dial(cfg); err != nil {
				return err
			}
			if err := start(cfg, s, cfg.replace); err != nil {
				return err
			}
		case <-tick.C:
			if st := s.Status(); st.Ended() {
				fmt.Printf("ended: %s failed=%t\n", st.Reason, st.Failed)
				return nil
			}
		case line := <-lines:
			if err := control(s, line); err != nil {
				if errors.Is(err, errQuit) {
					return nil
				}
				fmt.Println("command error:", err)
			}
		}
	}
}

var errQuit = errors.New("quit")

func control(s *airplay.Session, line string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := strings.Fields(line)
	if len(f) == 0 {
		return nil
	}
	arg := func(what string) (float64, error) {
		if len(f) < 2 {
			return 0, fmt.Errorf("%s needs %s", f[0], what)
		}
		return strconv.ParseFloat(f[1], 64)
	}
	switch f[0] {
	case "p":
		return s.Pause(ctx)
	case "r":
		return s.Resume(ctx)
	case "s":
		sec, err := arg("seconds")
		if err != nil {
			return err
		}
		return s.Seek(ctx, time.Duration(sec*float64(time.Second)))
	case "i":
		st, err := s.PlaybackInfo(ctx)
		fmt.Printf("info: %s pos=%s dur=%s rate=%g seek=%s..%s live=%t\n",
			st.State, st.Position, st.Duration, st.Rate, st.Seekable.Start, st.Seekable.End, st.Live)
		return err
	case "t":
		id, err := arg("a subtitle rendition (-1 hides)")
		if err != nil {
			return err
		}
		return s.SelectSubtitle(ctx, int(id))
	case "v":
		pct, err := arg("a volume 0..100 (0 mutes)")
		if err != nil {
			return err
		}
		return s.SetVolume(ctx, pct)
	case "g":
		v, err := s.Volume(ctx)
		if err == nil {
			fmt.Printf("volume: %.1f\n", v)
		}
		return err
	case "q":
		return errQuit
	}
	return fmt.Errorf("unknown command %q", f[0])
}

// speaker streams one source decoded by FFmpeg.
type speaker struct {
	s        *airplay.AudioSession
	ffmpeg   string
	media    string
	duration time.Duration
	live     bool
}

// play (re)starts the source at start, as a seek does.
func (sp *speaker) play(ctx context.Context, start time.Duration) error {
	src := utils.OpenAudioPCM(sp.media, &utils.TranscodeOptions{FFmpegPath: sp.ffmpeg, SeekSeconds: int(start / time.Second)})
	err := sp.s.Play(ctx, src, airplay.AudioOptions{Start: start, Duration: sp.duration, Live: sp.live})
	if err != nil {
		return err
	}
	began := time.Now()
	if err := sp.s.WaitStarted(ctx); err != nil {
		return err
	}
	fmt.Printf("streaming from %s after %s\n", start, time.Since(began).Round(time.Millisecond))
	return nil
}

func playAudio(cfg playConfig) error {
	ffmpeg, err := utils.ResolveFFmpegPath("")
	if err != nil {
		return err
	}
	sp := &speaker{ffmpeg: ffmpeg, media: cfg.url, live: cfg.po.Live}
	if !sp.live {
		pctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if streams, err := utils.GetMediaStreamsContext(pctx, ffmpeg, cfg.url); err == nil {
			sp.duration = time.Duration(streams.Duration * float64(time.Second))
		}
		cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.acceptTimeout+30*time.Second)
	began := time.Now()
	var prompted atomic.Bool
	sp.s, err = airplay.DialAudio(ctx, cfg.addr, cfg.auth, airplay.Options{
		PTP:            cfg.ptp,
		Name:           cfg.name,
		Logger:         cfg.log,
		AcceptTimeout:  cfg.acceptTimeout,
		StartTimeout:   cfg.startTimeout,
		OnAcceptPrompt: func() { prompted.Store(true); fmt.Println("waiting: accept the AirPlay request on the receiver") },
		OnStatus: func(st airplay.Status) {
			fmt.Printf("status: %s %s pos=%s dur=%s rate=%g started=%t failed=%t\n",
				st.State, st.Reason, st.Position.Round(10*time.Millisecond), st.Duration.Round(10*time.Millisecond), st.Rate, st.Started, st.Failed)
		},
	})
	cancel()
	if err != nil {
		return err
	}
	defer sp.s.Close()
	info := sp.s.Info()
	fmt.Printf("connected in %s (accept prompt: %t) model=%s family=%s duration=%s\n",
		time.Since(began).Round(time.Millisecond), prompted.Load(), info.Model, info.Family(), sp.duration.Round(time.Millisecond))

	ctx, cancel = context.WithTimeout(context.Background(), cfg.startTimeout+30*time.Second)
	err = sp.play(ctx, cfg.po.Start)
	if err == nil && cfg.volume >= 0 {
		// After the stream SETUP: some speakers ignore an earlier volume.
		if err := sp.s.SetVolume(ctx, cfg.volume); err != nil {
			fmt.Println("volume error:", err)
		}
	}
	cancel()
	if err != nil {
		return err
	}

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-sp.s.Done():
			return sp.s.Err()
		case <-tick.C:
			if st := sp.s.Status(); st.Ended() {
				fmt.Printf("ended: %s failed=%t pos=%s\n", st.Reason, st.Failed, st.Position.Round(10*time.Millisecond))
				return nil
			}
		case line, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			if err := sp.control(line); err != nil {
				if errors.Is(err, errQuit) {
					return nil
				}
				fmt.Println("command error:", err)
			}
		}
	}
}

func (sp *speaker) control(line string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := strings.Fields(line)
	if len(f) == 0 {
		return nil
	}
	arg := func(what string) (float64, error) {
		if len(f) < 2 {
			return 0, fmt.Errorf("%s needs %s", f[0], what)
		}
		return strconv.ParseFloat(f[1], 64)
	}
	fmt.Println("command:", line)
	switch f[0] {
	case "p":
		return sp.s.Pause(ctx)
	case "r":
		return sp.s.Resume(ctx)
	case "s":
		sec, err := arg("seconds")
		if err != nil {
			return err
		}
		if sp.live {
			return airplay.ErrNotSeekable
		}
		return sp.play(ctx, time.Duration(sec*float64(time.Second)))
	case "i":
		st := sp.s.Status()
		fmt.Printf("info: %s pos=%s dur=%s rate=%g\n", st.State, st.Position.Round(10*time.Millisecond), st.Duration, st.Rate)
		return nil
	case "v":
		pct, err := arg("a volume 0..100 (0 mutes)")
		if err != nil {
			return err
		}
		return sp.s.SetVolume(ctx, pct)
	case "g":
		v, err := sp.s.Volume(ctx)
		if err == nil {
			fmt.Printf("volume: %.1f\n", v)
		}
		return err
	case "q":
		return errQuit
	}
	return fmt.Errorf("unknown command %q", f[0])
}
