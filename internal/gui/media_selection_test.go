//go:build !(android || ios)

package gui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/driver/desktop"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/storage"
	"github.com/alexballas/refyne/v2/test"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

// onTestUI runs f on the UI thread, then waits until the dropdown lists the
// embedded subtitles of any media it selected.
func onTestUI(s *FyneScreen, f func()) {
	fyne.DoAndWait(f)
	s.waitSubtitleProbe(context.Background())
	fyne.DoAndWait(func() {})
}

func selectTestMedia(s *FyneScreen, path string) (err error) {
	onTestUI(s, func() { err = setCurrentMediaPath(s, path) })
	return err
}

func newMediaCardTestScreen(t *testing.T) (*FyneScreen, *mediaSelectionCard) {
	t.Helper()
	app := test.NewApp()
	t.Cleanup(app.Quit)
	// Fyne's test driver runs callbacks on the caller. Playback tests need
	// the same serialized UI updates as the real application's event loop.
	fyne.SetCurrentApp(&queuedUIApp{App: app, driver: &serialUIDriver{Driver: app.Driver()}})
	s := newQueueMediaSelectionTestScreen()
	// Without a window an error dialog panics and hides the error itself.
	s.Current = fyne.CurrentApp().NewWindow("Test")
	t.Cleanup(s.Current.Close)
	t.Cleanup(func() { s.workers.stop(); s.workers.wait() })
	s.ExternalMediaURL = widget.NewCheck("", nil)
	s.MediaBrowse = widget.NewButton("", nil)
	s.SubsBrowse = widget.NewButton("", nil)
	s.ClearMedia = widget.NewButton("", func() { clearmediaAction(s) })
	s.NextMediaCheck = widget.NewCheck("", nil)
	s.LoopSelectedCheck = widget.NewCheck("", nil)
	s.SkipNextButton = widget.NewButton("", nil)
	s.SkipPreviousButton = widget.NewButton("", nil)
	c := newMediaSelectionCard(s, widget.NewButton("", nil), widget.NewButton("", func() { clearsubsAction(s) }))
	return s, c
}

func TestMediaCardSourceSwitchAndClear(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	if !c.media.Visible() || s.MediaText.Visible() || !s.MediaBrowse.Visible() {
		t.Fatal("local empty state should show its selection row and Browse")
	}
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := selectTestMedia(s, path); err != nil {
		t.Fatal(err)
	}
	c.source.SetSelected(lang.L("URL"))
	if !s.ExternalMediaURL.Checked || !s.MediaText.Visible() || s.MediaText.Disabled() || c.media.Visible() || s.MediaBrowse.Visible() {
		t.Fatal("URL mode should replace the local selection with an editable URL")
	}
	s.MediaText.SetText("https://example.org/movie.mp4")
	onTestUI(s, func() { c.source.SetSelected(lang.L("Local File")) })
	if s.mediafile != path || !c.media.Visible() || c.media.path.Text != path {
		t.Fatal("switching back should restore the local selection")
	}
	test.Tap(s.ClearMedia)
	if s.mediafile != "" || !c.media.Visible() || !s.MediaBrowse.Visible() {
		t.Fatal("Clear should restore the empty state")
	}
}

func TestMediaCardSwitchFromTorrent(t *testing.T) {
	tt := []struct {
		name   string
		source string
	}{
		{"local file", "Local File"},
		{"URL", "URL"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, c := newMediaCardTestScreen(t)
			path := filepath.Join(t.TempDir(), "torrent", "movie.mp4")
			// Only source identity matters to the selection UI; no readers open.
			source := &struct{ mediasource.Source }{}
			t.Cleanup(mediasource.Register(path, source))
			s.mediafile = path
			c.refresh()
			if c.source.Selected != lang.L("Torrent") {
				t.Fatal("torrent selection should show Torrent")
			}

			var done <-chan struct{}
			fyne.DoAndWait(func() {
				c.source.SetSelected(lang.L(tc.source))
				c.refresh()
				if c.source.Selected != lang.L(tc.source) || s.mediafile != "" {
					t.Fatal("switching source must release the torrent selection without Clear")
				}
				if tc.source == "URL" {
					if !s.MediaText.Visible() || s.MediaText.Disabled() {
						t.Fatal("URL source must show editable input")
					}
					c.source.SetSelected(lang.L("Local File"))
					if s.mediafile != "" {
						t.Fatal("returning from URL must not restore the released torrent")
					}
				}
				if !s.MediaBrowse.Visible() || s.MediaBrowse.Disabled() {
					t.Fatal("local source must enable Browse")
				}
				local := filepath.Join(t.TempDir(), "local.mp4")
				if err := selectMediaPaths(s, []string{local}); err != nil {
					t.Fatal(err)
				}
				c.refresh()
				if s.mediafile != local || c.media.path.Text != local || c.source.Selected != lang.L("Local File") {
					t.Fatal("local file must replace the torrent selection")
				}
				done = s.torrentCancellationDone()
			})
			if done != nil {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("source switch cleanup blocked")
				}
			}
		})
	}
}

func TestMediaCardDropdownsAlign(t *testing.T) {
	_, c := newMediaCardTestScreen(t)
	c.content.Resize(c.content.MinSize())
	c.content.Refresh()
	selectors := c.content.Objects[0].(*fyne.Container)
	sourceRow := selectors.Objects[0].(*fyne.Container)
	subtitleRow := selectors.Objects[1].(*fyne.Container)
	if sourceRow.Size().Width != subtitleRow.Size().Width || sourceRow.Position().Y != subtitleRow.Position().Y || subtitleRow.Position().X < sourceRow.Position().X+sourceRow.Size().Width {
		t.Fatal("selectors must share one row with equal widths and no overlap")
	}
	if sourceRow.Objects[1].Position().X != subtitleRow.Objects[1].Position().X {
		t.Fatalf("dropdown positions differ: Source=%v Subtitles=%v", sourceRow.Objects[1].Position().X, subtitleRow.Objects[1].Position().X)
	}
}

func TestMediaTitleTooltipOnlyWhenTruncated(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	s.mediafile = "/media/a-long-movie-filename-with-a-full-descriptive-title.mp4"
	c.refresh()
	tt := []struct {
		name  string
		width float32
		want  string
	}{
		{"truncated", 400, filepath.Base(s.mediafile)},
		{"fits after resize", 1600, ""},
		{"truncated again", 400, filepath.Base(s.mediafile)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			c.content.Resize(fyne.NewSize(tc.width, c.content.MinSize().Height))
			c.media.text.MouseIn(&desktop.MouseEvent{})
			defer c.media.text.MouseOut()
			if got := c.media.text.ToolTip(); got != tc.want {
				t.Fatalf("tooltip = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMediaCardReservesHeightAcrossSources(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	media := newSectionCard("Media", c.content)
	playback := newSectionCard("Playback", widget.NewLabel("Controls"))
	column := container.NewVBox(media, playback)
	for _, width := range []float32{400, 640, 900} {
		for _, mode := range []string{subtitleAutomatic, subtitleExternal, subtitleEmbedded, subtitleNone} {
			c.subtitles.SetSelected(lang.L(mode))
			column.Resize(fyne.NewSize(width, column.MinSize().Height))
			column.Refresh()
			height, playbackY := media.Size().Height, playback.Position().Y
			tt := []struct {
				name, source, file string
			}{
				{"local selected", "Local File", "/media/movie.mp4"},
				{"URL", "URL", ""},
				{"local empty", "Local File", ""},
			}
			for _, tc := range tt {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					onTestUI(s, func() { c.source.SetSelected(lang.L(tc.source)) })
					s.mediafile = tc.file
					c.refresh()
					column.Refresh()
					if media.Size().Height != height || playback.Position().Y != playbackY {
						t.Fatalf("width %v: source change moved cards: media height %v (want %v), playback Y %v (want %v)", width, media.Size().Height, height, playback.Position().Y, playbackY)
					}
					area := c.content.Objects[1].(*fyne.Container)
					for _, control := range area.Objects {
						if control.Visible() && control.Position().Y+control.Size().Height > area.Size().Height {
							t.Fatal("visible control exceeds reserved media area")
						}
					}
				})
			}
		}
	}
	c.subtitles.SetSelected(lang.L(subtitleAutomatic))
	automaticHeight := c.content.MinSize().Height
	for _, mode := range []string{subtitleExternal, subtitleEmbedded} {
		c.subtitles.SetSelected(lang.L(mode))
		if c.content.MinSize().Height <= automaticHeight {
			t.Fatalf("%s controls should expand beyond Automatic height", mode)
		}
	}
	c.subtitles.SetSelected(lang.L(subtitleNone))
	if c.content.MinSize().Height != automaticHeight {
		t.Fatal("Automatic and None should leave no reserved subtitle space")
	}
}

func TestMediaCardSubtitleModes(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	dir := t.TempDir()
	movie := filepath.Join(dir, "movie.mp4")
	sidecar := filepath.Join(dir, "movie.srt")
	if err := os.WriteFile(sidecar, []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := selectTestMedia(s, movie); err != nil {
		t.Fatal(err)
	}
	if s.subsfile != sidecar {
		t.Fatal("Automatic should discover a matching subtitle")
	}
	tt := []struct {
		mode               string
		external, embedded bool
	}{
		{subtitleNone, false, false},
		{subtitleEmbedded, false, true},
		{subtitleExternal, true, false},
	}
	for _, tc := range tt {
		t.Run(tc.mode, func(t *testing.T) {
			c.subtitles.SetSelected(lang.L(tc.mode))
			if s.subsfile != "" || s.SelectInternalSubs.Selected != "" {
				t.Fatal("mode switch must clear the previous subtitle")
			}
			if c.subs.Visible() != tc.external || s.SelectInternalSubs.Visible() != tc.embedded {
				t.Fatal("only the selected mode's control should be visible")
			}
			c.content.Resize(c.content.MinSize())
			mediaArea := c.content.Objects[1]
			for _, control := range []fyne.CanvasObject{c.subs, s.SelectInternalSubs} {
				if control.Visible() && control.Position().Y < mediaArea.Position().Y+mediaArea.Size().Height {
					t.Fatal("subtitle controls must appear below source media info")
				}
			}
			if err := selectTestMedia(s, movie); err != nil {
				t.Fatal(err)
			}
			if s.subsfile != "" {
				t.Fatal("explicit subtitle mode must suppress automatic discovery")
			}
		})
	}
	// An embedded selection used to disable the external picker.
	c.subtitles.SetSelected(lang.L(subtitleEmbedded))
	s.SelectInternalSubs.Options = []string{"English"}
	s.SelectInternalSubs.SetSelected("English")
	if s.subsfile != "" || s.SelectInternalSubs.Selected != "English" {
		t.Fatal("embedded selection must replace any external subtitle")
	}
	c.subtitles.SetSelected(lang.L(subtitleExternal))
	if s.SubsBrowse.Disabled() {
		t.Fatal("External File must enable Browse after Embedded Track")
	}
	c.content.Resize(fyne.NewSize(900, c.content.MinSize().Height))
	emptyHeight := c.subs.Size().Height
	selectSubsFile(s, storage.NewFileURI(sidecar))
	c.content.Resize(fyne.NewSize(900, c.content.MinSize().Height))
	if s.subsfile != sidecar || c.subs.path.Text != sidecar {
		t.Fatal("external selection should keep the subtitle path")
	}
	if c.subs.Size().Height != emptyHeight || c.subs.text.Size().Height < c.media.text.MinSize().Height {
		t.Fatal("external picker must reserve enough height for filename and path before selection")
	}
	clearsubsAction(s)
	if s.subsfile != "" || !c.subs.Visible() {
		t.Fatal("Clear should leave the external picker available")
	}
	c.subtitles.SetSelected(lang.L(subtitleAutomatic))
	if s.subsfile != sidecar || s.CustomSubsCheck.Checked {
		t.Fatal("Automatic should restore discovery")
	}
	c.subtitles.SetSelected(lang.L(subtitleNone))
	selectSubsFile(s, storage.NewFileURI(sidecar))
	if c.subtitles.Selected != lang.L(subtitleExternal) || s.subsfile != sidecar {
		t.Fatal("dropping subtitles must switch to External File and retain selection")
	}
}

func TestMediaChangeSubtitleSelection(t *testing.T) {
	tt := []struct {
		name, mode                    string
		sameMedia, noMedia, clear     bool
		nextSidecar, wantPreviousSubs bool
	}{
		{name: "automatic selects next sidecar", mode: subtitleAutomatic, nextSidecar: true},
		{name: "automatic clears missing sidecar", mode: subtitleAutomatic},
		{name: "external clears on next show", mode: subtitleExternal},
		{name: "external does not enable automatic", mode: subtitleExternal, nextSidecar: true},
		{name: "embedded extraction clears on next show", mode: subtitleEmbedded},
		{name: "external survives same show selection", mode: subtitleExternal, sameMedia: true, wantPreviousSubs: true},
		{name: "external selected before media", mode: subtitleExternal, noMedia: true, wantPreviousSubs: true},
		{name: "clear media clears external", mode: subtitleExternal, clear: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, c := newMediaCardTestScreen(t)
			dir := t.TempDir()
			s.ffmpegPath = filepath.Join(dir, "missing-ffmpeg")
			current, next := filepath.Join(dir, "first.mp4"), filepath.Join(dir, "second.mp4")
			previousSubs, nextSubs := filepath.Join(dir, "first.srt"), filepath.Join(dir, "second.srt")
			for _, path := range []string{previousSubs, nextSubs} {
				if err := os.WriteFile(path, []byte("1\n00:00:00,000 --> 00:00:01,000\n"+filepath.Base(path)+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.nextSidecar {
				if err := os.Remove(nextSubs); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.noMedia {
				if err := selectTestMedia(s, current); err != nil {
					t.Fatal(err)
				}
			}
			c.subtitles.SetSelected(lang.L(tc.mode))
			if tc.mode == subtitleExternal {
				selectSubsFile(s, storage.NewFileURI(previousSubs))
			}
			if tc.mode == subtitleEmbedded {
				s.SelectInternalSubs.SetOptions([]string{"English"})
				s.SelectInternalSubs.SetSelected("English")
				s.subsfile = previousSubs
				s.tempFiles = append(s.tempFiles, previousSubs)
			}
			if tc.sameMedia {
				next = current
			}
			if tc.clear {
				clearCurrentMediaSelection(s)
			} else if err := selectTestMedia(s, next); err != nil {
				t.Fatal(err)
			}
			want := ""
			switch {
			case tc.wantPreviousSubs:
				want = previousSubs
			case tc.mode == subtitleAutomatic && tc.nextSidecar:
				want = nextSubs
			}
			if s.subsfile != want || c.subtitles.Selected != lang.L(tc.mode) {
				t.Fatalf("subtitles = %q, mode = %q; want %q, %q", s.subsfile, c.subtitles.Selected, want, lang.L(tc.mode))
			}
		})
	}
}

func TestSupersededSkipRestoresSubtitles(t *testing.T) {
	for _, mode := range []string{subtitleExternal, subtitleEmbedded} {
		t.Run(mode, func(t *testing.T) {
			s, c := newMediaCardTestScreen(t)
			dir := t.TempDir()
			s.ffmpegPath = filepath.Join(dir, "missing-ffmpeg")
			current, next, subs := filepath.Join(dir, "first.mp4"), filepath.Join(dir, "second.mp4"), filepath.Join(dir, "first.srt")
			if err := selectTestMedia(s, current); err != nil {
				t.Fatal(err)
			}
			c.subtitles.SetSelected(lang.L(mode))
			s.subsfile = subs
			origin := captureSkipOrigin(s)
			if err := selectTestMedia(s, next); err != nil {
				t.Fatal(err)
			}
			if s.subsfile != "" {
				t.Fatalf("skip target inherited %q", s.subsfile)
			}
			if err := origin.restore(s); err != nil {
				t.Fatal(err)
			}
			if s.mediafile != current || s.subsfile != subs || c.subtitles.Selected != lang.L(mode) {
				t.Fatalf("media = %q, subtitles = %q, mode = %q; want %q, %q, %q", s.mediafile, s.subsfile, c.subtitles.Selected, current, subs, lang.L(mode))
			}
		})
	}
}

func TestMediaCardFileRowsAlign(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	s.mediafile = "/media/a-long-movie-filename.mp4"
	c.subtitles.SetSelected(lang.L(subtitleExternal))
	s.subsfile = "/media/subtitles/a-long-subtitle-filename.srt"
	c.refresh()
	for _, width := range []float32{400, 640, 900} {
		c.content.Resize(fyne.NewSize(width, c.content.MinSize().Height))
		if c.media.Position().X != c.subs.Position().X || c.media.Size().Width != c.subs.Size().Width || c.media.Size().Width != width {
			t.Fatalf("file rows must share full-width bounds at width %v: media %v/%v subs %v/%v", width, c.media.Position(), c.media.Size(), c.subs.Position(), c.subs.Size())
		}
		if c.subs.Position().Y+c.subs.Size().Height > c.content.Size().Height {
			t.Fatal("subtitle row must fit within the card")
		}
		if c.media.text.Position().X != c.subs.text.Position().X {
			t.Fatal("file text padding must match")
		}
	}
}

func TestMediaCardURLKeepsFocusDuringRefresh(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	w := fyne.CurrentApp().NewWindow("Media")
	defer w.Close()
	w.SetContent(c.content)
	c.source.SetSelected(lang.L("URL"))
	w.Canvas().Focus(s.MediaText)
	s.MediaText.OnChanged = func(string) { c.refresh() }
	test.Type(s.MediaText, "https://example.org/video.mp4")
	if w.Canvas().Focused() != s.MediaText || s.MediaText.Text != "https://example.org/video.mp4" {
		t.Fatal("URL edits must retain input focus and content")
	}
	s.ExternalMediaURL.Disable()
	c.refresh()
	if !c.source.Disabled() || !c.subtitles.Disabled() {
		t.Fatal("live-stream input lock must apply to both selectors")
	}
	s.ExternalMediaURL.Enable()
	c.refresh()
	if c.source.Disabled() || c.subtitles.Disabled() {
		t.Fatal("selectors must unlock after live streaming")
	}
}

func TestMediaCardEmbeddedPickerExplainsProbe(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, ffmpegErr := utils.GetSubs(filepath.Join(t.TempDir(), "missing-ffmpeg"), media)
	if ffmpegErr == nil {
		t.Fatal("probe with missing ffmpeg succeeded")
	}
	ffmpegHint := lang.L("ffmpeg is required. install it or update ffmpeg path in Settings")
	tt := []struct {
		name        string
		tracks      []string
		err         error
		wantEnabled bool
		placeholder string
		toolTip     string
	}{
		{"ffmpeg missing", nil, ffmpegErr, false, lang.L("Requires ffmpeg"), ffmpegHint},
		{"no tracks", nil, utils.ErrNoSubs, false, lang.L("No Embedded Subs"), ""},
		{"tracks found", []string{"eng"}, nil, true, lang.L("Embedded Subs"), ""},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s, c := newMediaCardTestScreen(t)
			s.internalSubsToolTip = newHotkeySelect(nil, nil, nil)
			s.SelectInternalSubs = &s.internalSubsToolTip.Select.Select
			s.mediafile = media
			// Start from the ffmpeg hint so stale explanations would show.
			showInternalSubsProbe(s, nil, ffmpegErr)
			showInternalSubsProbe(s, tc.tracks, tc.err)
			c.subtitles.SetSelected(lang.L(subtitleEmbedded))
			if got := !s.SelectInternalSubs.Disabled(); got != tc.wantEnabled {
				t.Fatalf("embedded picker enabled = %v, want %v", got, tc.wantEnabled)
			}
			if got := s.SelectInternalSubs.PlaceHolder; got != tc.placeholder {
				t.Fatalf("placeholder = %q, want %q", got, tc.placeholder)
			}
			if got := s.internalSubsToolTip.ToolTip(); got != tc.toolTip {
				t.Fatalf("tooltip = %q, want %q", got, tc.toolTip)
			}
		})
	}
}

func TestDropMediaWithSubtitleKeepsDroppedSubtitle(t *testing.T) {
	s, c := newMediaCardTestScreen(t)
	dir := t.TempDir()
	s.ffmpegPath = filepath.Join(dir, "missing-ffmpeg")
	current, next := filepath.Join(dir, "first.mp4"), filepath.Join(dir, "second.mp4")
	previousSubs, droppedSubs := filepath.Join(dir, "first.srt"), filepath.Join(dir, "dropped.srt")
	for _, path := range []string{current, next, previousSubs, droppedSubs} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := selectTestMedia(s, current); err != nil {
		t.Fatal(err)
	}
	if s.subsfile != previousSubs {
		t.Fatalf("setup subtitles = %q, want sidecar %q", s.subsfile, previousSubs)
	}
	fyne.DoAndWait(func() {
		handleDroppedFiles(s, nil, droppedMediaModeReplace, []fyne.URI{storage.NewFileURI(next), storage.NewFileURI(droppedSubs)})
	})
	// The background subtitle probe must not undo the dropped subtitle.
	s.workers.wait()
	if s.mediafile != next || s.subsfile != droppedSubs {
		t.Fatalf("after drop media = %q, subtitles = %q; want %q, %q", s.mediafile, s.subsfile, next, droppedSubs)
	}
	if c.subtitles.Selected != lang.L(subtitleExternal) {
		t.Fatalf("subtitle mode = %q, want %q", c.subtitles.Selected, lang.L(subtitleExternal))
	}
}
