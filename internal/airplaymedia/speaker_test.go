package airplaymedia

import (
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/utils"
)

func mp3Streams() *utils.MediaStreams {
	return &utils.MediaStreams{
		FormatNames: []string{"mp3"},
		Duration:    200,
		Audio:       []utils.AudioStream{{Index: 0, Codec: "mp3", Channels: 2, SampleRate: 44100, Default: true}},
	}
}

func estimatedMP3() *utils.MediaStreams {
	s := mp3Streams()
	s.Duration, s.DurationEstimated = 54, true
	return s
}

func twoTracks() *utils.MediaStreams {
	s := mp3Streams()
	s.Audio = append(s.Audio, utils.AudioStream{Index: 1, Codec: "aac", Channels: 2, SampleRate: 48000})
	return s
}

// speakerWant is the part of Prepared a speaker test checks.
type speakerWant struct {
	Form                 Form
	Path, URL, MediaType string
	Start                time.Duration
	Duration             float64
	Seekable, Live       bool
	AudioTrack           int
}

func TestPrepareSpeaker(t *testing.T) {
	tt := []struct {
		name     string
		have     bool
		streams  *utils.MediaStreams // nil: one MP3 track
		probeErr error
		req      Request
		want     speakerWant
		probed   bool
		// copyDuration answers the stream-copy measure; copied: it ran.
		copyDuration float64
		copied       bool
		wantErr      error
	}{
		{
			// No remux, transcode or subtitles: the client decodes the file as served.
			name: "local file served as-is", have: true,
			req: Request{Media: "/music/song.mp3", SeekSeconds: 30, ForceTranscode: true, SubtitlePath: "/music/song.srt"},
			want: speakerWant{
				Form: FormDirectFile, Path: "/music/song.mp3", MediaType: "audio/mpeg", Start: 30 * time.Second,
				Duration: 200, Seekable: true,
			},
			probed: true,
		},
		{
			name: "chosen second track kept", have: true, streams: twoTracks(),
			req:    Request{Media: "/music/live.mka", AudioTrack: 2},
			want:   speakerWant{Form: FormDirectFile, Path: "/music/live.mka", Duration: 200, Seekable: true, AudioTrack: 2},
			probed: true,
		},
		{
			// FFmpeg would fail to map a missing track: decode the default.
			name: "missing track falls back to the default", have: true,
			req:    Request{Media: "/music/song.mp3", AudioTrack: 3},
			want:   speakerWant{Form: FormDirectFile, Path: "/music/song.mp3", MediaType: "audio/mpeg", Duration: 200, Seekable: true},
			probed: true,
		},
		{
			name: "remote file passed for FFmpeg", have: true,
			req:    Request{Media: "https://example.com/a.flac", MediaType: "audio/flac"},
			want:   speakerWant{Form: FormDirectURL, URL: "https://example.com/a.flac", MediaType: "audio/flac", Duration: 200, Seekable: true},
			probed: true,
		},
		{
			name: "radio is live and not probed", have: true,
			req:  Request{Media: "http://radio.example/stream", MediaType: "audio/ogg", Live: true, SeekSeconds: 10},
			want: speakerWant{Form: FormDirectURL, URL: "http://radio.example/stream", MediaType: "audio/ogg", Live: true},
		},
		{
			// Sniffed MIME and extension name the container: WMA, MKA and
			// MP3 in MP4 hold only audio.
			name: "audio in a video container plays", have: true,
			req:    Request{Media: "/music/tone.wma", MediaType: "video/x-ms-wmv"},
			want:   speakerWant{Form: FormDirectFile, Path: "/music/tone.wma", MediaType: "video/x-ms-wmv", Duration: 200, Seekable: true},
			probed: true,
		},
		{
			name: "remote audio in a video container plays", have: true,
			req:    Request{Media: "https://example.com/mp3_in.m4a", MediaType: "video/mp4"},
			want:   speakerWant{Form: FormDirectURL, URL: "https://example.com/mp3_in.m4a", MediaType: "video/mp4", Duration: 200, Seekable: true},
			probed: true,
		},
		{
			// MP3 without Xing: the probe guessed 54s from the bitrate. The
			// packets say 60s; the guess ended the timeline and clamped seeks.
			name: "estimated local duration measured", have: true, streams: estimatedMP3(), copyDuration: 60,
			req:    Request{Media: "/music/vbr.mp3"},
			want:   speakerWant{Form: FormDirectFile, Path: "/music/vbr.mp3", MediaType: "audio/mpeg", Duration: 60, Seekable: true},
			probed: true, copied: true,
		},
		{
			// Server mode passes the file as a confined reader.
			name: "estimated duration of a served file measured", have: true, streams: estimatedMP3(), copyDuration: 60,
			req:    Request{Media: "media.mp3", Open: func() (io.ReadSeekCloser, error) { return nopSeekCloser{strings.NewReader("x")}, nil }},
			want:   speakerWant{Form: FormDirectFile, MediaType: "audio/mpeg", Duration: 60, Seekable: true},
			probed: true, copied: true,
		},
		{
			// Measuring would download the whole file.
			name: "estimated remote duration kept", have: true, streams: estimatedMP3(), copyDuration: 60,
			req:    Request{Media: "https://example.com/vbr.mp3", MediaType: "audio/mpeg"},
			want:   speakerWant{Form: FormDirectURL, URL: "https://example.com/vbr.mp3", MediaType: "audio/mpeg", Duration: 54, Seekable: true},
			probed: true,
		},
		{name: "video refused", have: true, streams: h264AAC("matroska"), req: Request{Media: "/films/movie.mkv"}, wantErr: ErrSpeakerAudioOnly},
		{name: "remote video refused", have: true, streams: h264AAC("mov"), req: Request{Media: "https://example.com/movie.mp4", MediaType: "video/mp4"}, wantErr: ErrSpeakerAudioOnly},
		{
			// Network probe failures cannot rule out video.
			name: "unprobed remote video refused", have: true, probeErr: errors.New("timeout"),
			req: Request{Media: "https://example.com/movie.mkv"}, wantErr: ErrSpeakerAudioOnly,
		},
		{name: "live video refused", have: true, req: Request{Media: "http://tv.example/live.ts", MediaType: "video/mp2t", Live: true}, wantErr: ErrSpeakerAudioOnly},
		{name: "image refused", have: true, req: Request{Media: "/pics/cat.jpg"}, wantErr: ErrSpeakerAudioOnly},
		{name: "gif refused", have: true, req: Request{Media: "/pics/cat.gif"}, wantErr: ErrSpeakerAudioOnly},
		{name: "webp refused", have: true, req: Request{Media: "/pics/cat.WEBP"}, wantErr: ErrSpeakerAudioOnly},
		{name: "FFmpeg required", req: Request{Media: "/music/song.mp3"}, wantErr: ErrFFmpegRequired},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeEnv{have: tc.have, streams: cmp.Or(tc.streams, mp3Streams()), probeErr: tc.probeErr, copyDuration: tc.copyDuration}
			e.install(t)
			tc.req.Speaker, tc.req.EmbeddedSubtitle, tc.req.WorkDir = true, -1, t.TempDir()
			p, err := Prepare(context.Background(), tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Prepare() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			defer p.Cleanup()
			w := tc.want
			if p.Form != w.Form || p.Path != w.Path || p.URL != w.URL || p.MediaType != w.MediaType ||
				p.Start != w.Start || p.Duration != w.Duration || p.Seekable != w.Seekable || p.Live != w.Live ||
				p.AudioTrack != w.AudioTrack || !p.Speaker || p.Job != nil || p.TranscodeFallback {
				t.Fatalf("prepared %+v\nwant %+v", p, w)
			}
			if probed := len(e.probed) > 0; probed != tc.probed {
				t.Fatalf("probed = %v, want %v", probed, tc.probed)
			}
			if copied := len(e.copied) > 0; copied != tc.copied {
				t.Fatalf("stream-copy measured = %v, want %v", copied, tc.copied)
			}
		})
	}
}

func TestPrepareSpeakerRadioReportsTitles(t *testing.T) {
	e := fakeEnv{have: true}
	e.install(t)
	var input any
	orig := openPCM
	openPCM = func(in any, _ *utils.TranscodeOptions) io.ReadCloser {
		input = in
		return io.NopCloser(strings.NewReader(""))
	}
	t.Cleanup(func() { openPCM = orig })
	var title string
	const station = "http://radio.example/stream"
	p, err := Prepare(context.Background(), Request{
		Media: station, MediaType: "audio/ogg", Live: true, Speaker: true,
		OnTitle: func(s string) { title = s }, EmbeddedSubtitle: -1, WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	defer p.Cleanup()
	if p.PCM == nil {
		t.Fatal("no PCM opener: the station would decode without its titles")
	}
	if _, err := p.PCM(context.Background(), 0); err != nil {
		t.Fatalf("PCM open: %v", err)
	}
	src, ok := input.(utils.RemoteAudio)
	if !ok || src.URL != station || src.OnTitle == nil {
		t.Fatalf("decoder input %#v, want the station with its title hook", input)
	}
	src.OnTitle("Song")
	if title != "Song" {
		t.Fatalf("title %q reached the caller, want %q", title, "Song")
	}
}

func TestPrepareSpeakerStdinReadsOnce(t *testing.T) {
	e := fakeEnv{have: true}
	e.install(t)
	stdin := &closeRecorder{Reader: strings.NewReader("")}
	p, err := Prepare(context.Background(), Request{Media: "-", Stdin: stdin, Speaker: true, EmbeddedSubtitle: -1, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if p.Form != FormPCM || !p.Live || p.Seekable || p.PCM == nil {
		t.Fatalf("form %s live %v seekable %v; want live FormPCM", p.Form, p.Live, p.Seekable)
	}
	src, err := p.PCM(context.Background(), 0)
	if err != nil {
		t.Fatalf("first PCM open: %v", err)
	}
	_ = src.Close()
	if _, err := p.PCM(context.Background(), 10*time.Second); !errors.Is(err, airplay.ErrNotSeekable) {
		t.Fatalf("second PCM open = %v, want ErrNotSeekable: piped input cannot be read again", err)
	}
	p.Cleanup()
	if !stdin.closed {
		t.Fatal("Cleanup left stdin open")
	}
}
