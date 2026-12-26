package controller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/playback"
)

// castTransport is a Chromecast: it seeks natively, in seconds.
type castTransport struct{ *fakeTransport }

func (t castTransport) Seek(_ context.Context, seconds int) error {
	t.log.add("cast-seek:" + strconv.Itoa(seconds))
	return nil
}

func (castTransport) Status(context.Context) (playback.CastStatus, error) {
	return playback.CastStatus{PlayerState: "PLAYING"}, nil
}

type castFactory struct{ *fakeFactory }

func (f castFactory) Open(ctx context.Context, device playback.Device) (Transport, error) {
	if _, err := f.fakeFactory.Open(ctx, device); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return castTransport{f.opened[len(f.opened)-1]}, nil
}

// A media server answering a Chromecast transcode with VOD HLS makes the
// cast behave like direct play: the receiver owns duration and seeking.
// A progressive transcode keeps the probed duration and restarts to seek.
func TestChromecastTranscodeVODHLSOrProgressive(t *testing.T) {
	tt := []struct {
		name string
		form playback.MediaRoute
		// want of the LOAD and the monitor.
		wantHLS      bool
		wantDuration float64
		wantSeekable bool
		// wantSeek is the event a seek to 30s produces.
		wantSeek string
	}{
		{
			name:         "vod hls",
			form:         playback.MediaRoute{MediaType: "application/vnd.apple.mpegurl", Seekable: true, VODHLS: true},
			wantHLS:      true,
			wantDuration: 0,
			wantSeekable: true,
			wantSeek:     "cast-seek:30",
		},
		{
			// The server could not start HLS and kept its progressive route.
			name:         "progressive fallback",
			wantDuration: 100,
			wantSeek:     "load-existing:cast",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			device := playback.Device{ID: "cast", Protocol: "Chromecast"}
			log := &eventLog{}
			factory := &fakeFactory{log: log}
			server := &fakeServer{log: log, form: tc.form}
			monitors := make(chan playback.MonitorConfig, 4)
			c := New(Config{
				Discovery:        newFakeDiscovery(device),
				TransportFactory: castFactory{factory},
				MediaServer:      server,
				OperationTimeout: time.Second,
				DurationProbe: func(context.Context, playback.SourceOpener) (float64, error) {
					return 100, nil
				},
				RunMonitor: func(_ context.Context, cfg playback.MonitorConfig, _ playback.Device, _ Transport) {
					monitors <- cfg
				},
			})
			defer c.Close()
			awaitDevices(t, c, 1)
			c.SelectDevice(context.Background(), Mutation{}, device.ID)
			media := testMedia("movie.mkv", mediamodel.MediaKindVideo)
			media.AbsolutePath, media.MIMEType = "/library/movie.mkv", "video/x-matroska"
			c.SelectMedia(context.Background(), Mutation{}, media)
			c.SetTranscode(context.Background(), Mutation{}, true)
			if result := c.Play(context.Background(), PlayRequest{}); !result.OK() {
				t.Fatal(result)
			}

			// The server gets what it needs to decide and to run FFmpeg.
			server.mu.Lock()
			request := server.last
			server.mu.Unlock()
			if request.SourcePath != "/library/movie.mkv" || request.SourceType != "video/x-matroska" || !request.Transcode || request.Duration != 100 {
				t.Fatalf("server request = %+v", request)
			}
			factory.mu.Lock()
			load := factory.opened[0].load
			factory.mu.Unlock()
			if load.VODHLS != tc.wantHLS || load.Duration != tc.wantDuration || load.Seekable != tc.wantSeekable || load.Transcode == tc.wantHLS {
				t.Fatalf("load = %+v", load)
			}
			if cfg := <-monitors; cfg.ExpectedDuration != int(tc.wantDuration) || cfg.SeekOffset != 0 {
				t.Fatalf("monitor = %+v", cfg)
			}

			// The timeline is the receiver's.
			playing, _ := c.Snapshot(context.Background())
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Position: 1, Duration: 100})
			awaitSnapshotState(t, c, func(s Snapshot) bool { return s.Duration == 100 })
			if result := c.Seek(context.Background(), SeekRequest{Seconds: 30}); !result.OK() {
				t.Fatal(result)
			}
			events := log.snapshot()
			if !slices.Contains(events, tc.wantSeek) {
				t.Fatalf("seek events = %v, want %s", events, tc.wantSeek)
			}
			restarted := slices.Contains(events, "server:stop")
			if restarted == tc.wantHLS {
				t.Fatalf("media server restarted = %v on seek: %v", restarted, events)
			}
			if cfg := <-monitors; tc.wantHLS && cfg.SeekOffset != 0 {
				t.Fatalf("monitor after seek = %+v, want no offset", cfg)
			}
			// A restart must keep the form the receiver was loaded with:
			// a progressive session never turns into HLS on a seek.
			server.mu.Lock()
			restart := server.last
			server.mu.Unlock()
			if !tc.wantHLS && restart.SourcePath != "" {
				t.Fatalf("restart offers HLS a source: %+v", restart)
			}

			// The receiver goes idle when the encoder behind it fails:
			// only for HLS does the server know, and report an error.
			server.mu.Lock()
			server.transcodeErr = errors.New("ffmpeg died")
			server.mu.Unlock()
			playing, _ = c.Snapshot(context.Background())
			c.HandleMonitorEvent(context.Background(), playback.MonitorEvent{Generation: playing.Generation, Terminal: playback.TerminalFinished})
			wantReason, wantError := playback.TerminalFinished, ""
			if tc.wantHLS {
				wantReason, wantError = playback.TerminalError, "video transcode failed"
			}
			stopped := awaitSnapshotState(t, c, func(s Snapshot) bool { return s.TerminalReason != "" })
			if stopped.TerminalReason != wantReason || stopped.LastError != wantError {
				t.Fatalf("terminal = %q, error = %q, want %q, %q", stopped.TerminalReason, stopped.LastError, wantReason, wantError)
			}
		})
	}
}
