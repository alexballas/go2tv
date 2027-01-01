//go:build !(android || ios)

package servermode

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/internal/controller"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mediaserver"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/internal/playback"
)

type gaplessRenderer struct {
	playback.Transport
	loaded, staged chan string
}

func (r *gaplessRenderer) Start(context.Context)         {}
func (r *gaplessRenderer) Refresh(context.Context) error { return nil }
func (r *gaplessRenderer) Snapshot() []playback.Device   { return nil }
func (r *gaplessRenderer) Subscribe(int) (<-chan []playback.Device, func()) {
	devices := make(chan []playback.Device, 1)
	devices <- []playback.Device{{ID: "tv", Name: "TV", Protocol: "DLNA"}}
	return devices, func() {}
}
func (r *gaplessRenderer) Open(context.Context, playback.Device) (playback.Transport, error) {
	return r, nil
}
func (r *gaplessRenderer) Load(_ context.Context, load playback.LoadRequest) error {
	r.loaded <- load.MediaURL
	return nil
}
func (r *gaplessRenderer) Play(context.Context) error  { return nil }
func (r *gaplessRenderer) Stop(context.Context) error  { return nil }
func (r *gaplessRenderer) Close(context.Context) error { return nil }
func (r *gaplessRenderer) SetNext(_ context.Context, load playback.LoadRequest) error {
	r.staged <- load.MediaURL
	return nil
}
func (r *gaplessRenderer) NextURI(context.Context) (string, error) { return "", nil }
func (r *gaplessRenderer) ClearNext(context.Context) error         { return nil }

type namedSource struct {
	mediasource.Source
	name string
}

// A transcoded torrent item burns its embedded captions whether the renderer
// was told to play it or staged it as the gapless next item.
func TestGaplessTorrentItemKeepsEmbeddedCaptions(t *testing.T) {
	burned := make(chan mediasource.Source, 1)
	server := &runtimeMediaServer{Server: mediaserver.New(mediaserver.Config{
		ListenAddr: "127.0.0.1:0",
		Transcode: func(ctx context.Context, _ http.ResponseWriter, _ io.ReadCloser, request playback.ServerRequest) error {
			opts, cleanup, err := transcodeOptions(ctx, request, "ffmpeg")
			if err != nil {
				return err
			}
			defer cleanup()
			burned <- opts.TorrentSource
			return nil
		},
	})}
	renderer := &gaplessRenderer{loaded: make(chan string, 1), staged: make(chan string, 4)}
	control := controller.New(controller.Config{Discovery: renderer, TransportFactory: renderer, MediaServer: server})
	t.Cleanup(control.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	ok := func(result controller.Result) {
		t.Helper()
		if !result.OK() {
			t.Fatal(result)
		}
	}
	// fetch is the renderer playing the URL it got; it returns whose captions
	// FFmpeg burns.
	fetch := func(urls <-chan string) string {
		t.Helper()
		select {
		case url := <-urls:
			response, err := http.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
		case <-ctx.Done():
			t.Fatal("renderer got no URL")
		}
		if source, isTorrent := (<-burned).(namedSource); isTorrent {
			return source.name
		}
		return ""
	}

	for _, name := range []string{"one.mkv", "two.mkv"} {
		open := subtitleTestOpener("video")
		ok(control.AddQueueItem(ctx, controller.QueueAddRequest{Media: controller.MediaRef{
			RootID: "torrent", ID: name, Name: name, Kind: mediamodel.MediaKindVideo, MIMEType: "video/x-matroska",
			OpenDirect: open, OpenTranscode: open, TorrentSource: namedSource{name: name},
		}}).Result)
	}
	for snapshot := (controller.Snapshot{}); len(snapshot.Devices) == 0; {
		var err error
		if snapshot, err = control.Snapshot(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ok(control.SelectDevice(ctx, controller.Mutation{}, "tv"))
	ok(control.SetTranscode(ctx, controller.Mutation{}, true))
	policy := controller.Policy{AutoPlayNext: true, GaplessEnabled: true}
	ok(control.SetPolicy(ctx, controller.PolicyRequest{Policy: policy}))
	queue, err := control.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ok(control.Play(ctx, controller.PlayRequest{QueueItemID: queue.Queue[0].ID}))

	if got := fetch(renderer.loaded); got != "one.mkv" {
		t.Fatalf("played item burns captions of %q", got)
	}
	if got := fetch(renderer.staged); got != "two.mkv" {
		t.Fatalf("staged item burns captions of %q, want two.mkv", got)
	}
	// The staged item follows the setting, as an item started now would.
	policy.DisableTorrentSubtitles = true
	ok(control.SetPolicy(ctx, controller.PolicyRequest{Policy: policy}))
	if got := fetch(renderer.staged); got != "" {
		t.Fatalf("staged item burns captions of %q with automatic captions off", got)
	}
}
