//go:build !(android || ios)

package gui

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/canvas"
	"github.com/alexballas/refyne/v2/container"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/layout"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

const streamDetailsInterval = time.Second

// streamDetailsView is the card showing the format of the running cast. Its
// fields belong to the UI thread.
type streamDetailsView struct {
	card  *widget.Card
	text  *widget.RichText
	rows  []streamDetailsRow // in text
	more  *widget.Label      // collapsed until asked for
	net   *fyne.Container    // hidden when nothing is served
	rate  *widget.Label
	chart *networkChart
	stop  context.CancelFunc
}

// streamDetails is what one cast sends. Go2TV cannot see what the device
// decodes, only what it is given.
type streamDetails struct {
	source    *utils.MediaStreams // nil until known
	mediaType string              // stands in for an unknown source
	converted bool
	sent      utils.TranscodeInfo
	reason    string // why it is converted, "" when unknown
	subtitles string
	// torrent: subtitles only holds if the source has a text track.
	torrent bool
}

// streamDetailsRow is a bold label and value, with lines below.
type streamDetailsRow struct {
	label string
	mark  fyne.ThemeColorName // dot before value: untouched or changed; "" for none
	value string
	lines string
}

const (
	markOriginal = theme.ColorNameSuccess
	markChanged  = theme.ColorNameWarning
)

// streamDetailsContent fills the card; without rows it hides.
type streamDetailsContent struct {
	rows []streamDetailsRow
	more string
	// rate is the current transfer in Mb/s, negative when nothing is served;
	// rates has one per second.
	rate  float64
	rates []float64
}

func newStreamDetailsView() *streamDetailsView {
	label := func(text string) *widget.Label {
		l := widget.NewLabel(text)
		l.Wrapping, l.SizeName = fyne.TextWrapWord, theme.SizeNameCaptionText
		return l
	}
	v := &streamDetailsView{text: widget.NewRichText(), more: label(""), rate: label(""), chart: newNetworkChart()}
	v.text.Wrapping = fyne.TextWrapWord
	title := label(lang.L("Transfer to the device"))
	title.TextStyle.Bold = true
	v.net = container.New(layout.NewCustomPaddedVBoxLayout(0), title, container.New(layout.NewCustomPaddedLayout(0, 0, theme.InnerPadding(), theme.InnerPadding()), v.chart.box), v.rate,
		label(lang.L("The device may fetch in bursts to fill its buffer: peaks and pauses are normal.")))
	v.card = widget.NewCard(lang.L("Stream Details"), "", container.New(layout.NewCustomPaddedVBoxLayout(0), v.text, v.net,
		widget.NewAccordion(widget.NewAccordionItem(lang.L("More details"), v.more))))
	v.card.Hide()
	return v
}

// refreshStreamDetails follows the cast while one plays. UI thread only.
func (s *FyneScreen) refreshStreamDetails() {
	view := s.streamDetails
	if view == nil {
		return
	}
	state := s.getScreenState()
	if state != "Playing" && state != "Paused" || s.renderGate.remoteLeaseHeld() {
		if view.stop != nil {
			view.stop()
			view.stop = nil
		}
		view.card.Hide()
		return
	}
	if view.stop != nil {
		return
	}
	ctx, finish, ok := s.beginWork()
	if !ok {
		return
	}
	watchCtx, stop := context.WithCancel(ctx)
	view.stop = stop
	go func() {
		defer finish()
		s.watchStreamDetails(watchCtx, view)
	}()
}

func (s *FyneScreen) watchStreamDetails(ctx context.Context, view *streamDetailsView) {
	tick := time.NewTicker(streamDetailsInterval)
	defer tick.Stop()
	var probe streamDetailsProbe
	for {
		content := s.streamDetailsContent(ctx, &probe)
		fyne.Do(func() {
			if ctx.Err() == nil {
				view.show(content)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// streamDetailsProbe keeps what is read once per media.
type streamDetailsProbe struct {
	path   string
	source *utils.MediaStreams
	// compat: go2tv turned Transcode on for a Chromecast. Kept from the start,
	// as selecting other media resets it.
	compat bool
	rate   networkRate
}

// streamDetailsContent describes what plays now. It probes media once,
// when the cast moves on to it.
func (s *FyneScreen) streamDetailsContent(ctx context.Context, probe *streamDetailsProbe) streamDetailsContent {
	details, path, ok := s.currentStreamDetails()
	if ok && path != probe.path {
		s.audio.mu.Lock()
		compat := s.audio.compatTranscode
		s.audio.mu.Unlock()
		*probe = streamDetailsProbe{path: path, compat: compat, rate: probe.rate}
		// FFmpeg already describes a URL it converts: do not open it twice.
		if !details.converted || !isRemoteMedia(path) {
			probe.source = s.probeStreamDetails(ctx, path)
			// The probe takes time: the cast may be another one by now.
			details, path, ok = s.currentStreamDetails()
		}
	}
	if !ok {
		return streamDetailsContent{}
	}
	if path == probe.path {
		details.source = probe.source
		if probe.compat && details.reason == lang.L("Transcode is on") {
			details.reason = lang.L("the Chromecast cannot play the original")
		}
	}
	server := s.currentHTTPServer()
	content := details.content()
	content.rate, content.rates = probe.rate.update(server, server.SentBytes(), time.Now())
	return content
}

const (
	// networkRateWindow evens out devices that fetch in bursts.
	networkRateWindow  = 5 * time.Second
	networkChartPoints = 60 // one per streamDetailsInterval
)

// networkRate follows what a server sent.
type networkRate struct {
	server  *httphandlers.HTTPserver
	samples []networkSample
}

type networkSample struct {
	at   time.Time
	sent int64
}

// update returns the Mb/s of the last networkRateWindow, negative without a
// server that sent anything, and those between samples.
func (r *networkRate) update(server *httphandlers.HTTPserver, sent int64, now time.Time) (float64, []float64) {
	if server != r.server {
		*r = networkRate{server: server}
	}
	r.samples = append(r.samples, networkSample{now, sent})
	if len(r.samples) > networkChartPoints+1 {
		r.samples = r.samples[1:]
	}
	if server == nil || sent == 0 || len(r.samples) < 2 {
		return -1, nil
	}
	var rates []float64
	for i, sample := range r.samples[1:] {
		rates = append(rates, sample.rateSince(r.samples[i]))
	}
	// From the last sample before the window.
	first := slices.IndexFunc(r.samples, func(s networkSample) bool { return now.Sub(s.at) < networkRateWindow })
	return networkSample{now, sent}.rateSince(r.samples[max(first-1, 0)]), rates
}

func (s networkSample) rateSince(before networkSample) float64 {
	elapsed := s.at.Sub(before.at).Seconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(s.sent-before.sent) * 8 / 1e6 / elapsed
}

// networkChart draws a bar per second, the latest at the right.
type networkChart struct {
	box  *fyne.Container
	bars []*canvas.Rectangle
	base *canvas.Rectangle
	rate []float64
	peak float64
}

func newNetworkChart() *networkChart {
	c := &networkChart{base: canvas.NewRectangle(nil)}
	c.box = container.New(c, c.base)
	for range networkChartPoints {
		bar := canvas.NewRectangle(nil)
		c.bars = append(c.bars, bar)
		c.box.Add(bar)
	}
	return c
}

func (c *networkChart) MinSize([]fyne.CanvasObject) fyne.Size { return fyne.NewSize(120, 40) }

func (c *networkChart) Layout(_ []fyne.CanvasObject, size fyne.Size) {
	step := size.Width / networkChartPoints
	c.base.Move(fyne.NewPos(0, size.Height-1))
	c.base.Resize(fyne.NewSize(size.Width, 1))
	for i, bar := range c.bars {
		height := float32(0)
		if at := i - networkChartPoints + len(c.rate); at >= 0 && c.peak > 0 {
			height = (size.Height - 1) * float32(c.rate[at]/c.peak)
		}
		bar.Move(fyne.NewPos(step*float32(i), size.Height-1-height))
		bar.Resize(fyne.NewSize(max(step-1, 1), height))
	}
}

func (c *networkChart) show(rates []float64) {
	c.rate, c.peak = rates, slices.Max(rates)
	c.base.FillColor = theme.Color(theme.ColorNameSeparator)
	for _, bar := range c.bars {
		bar.FillColor = theme.Color(theme.ColorNamePrimary)
	}
	c.box.Refresh()
}

func (v *streamDetailsView) show(content streamDetailsContent) {
	if len(content.rows) == 0 {
		v.card.Hide()
		return
	}
	if !slices.Equal(v.rows, content.rows) {
		v.rows = content.rows
		v.text.Segments = streamDetailsSegments(content.rows)
		v.text.Refresh()
	}
	if v.more.Text != content.more {
		v.more.SetText(content.more)
	}
	if content.rate < 0 {
		v.net.Hide()
	} else {
		v.chart.show(content.rates)
		v.rate.SetText(fmt.Sprintf(lang.L("Now %s · peak %s in the last 60 s"), rateName(content.rate), rateName(v.chart.peak)))
		v.net.Show()
	}
	v.card.Show()
}

func streamDetailsSegments(rows []streamDetailsRow) []widget.RichTextSegment {
	var segments []widget.RichTextSegment
	add := func(text string, style widget.RichTextStyle) {
		style.SizeName = theme.SizeNameCaptionText
		segments = append(segments, &widget.TextSegment{Text: text, Style: style})
	}
	for _, row := range rows {
		if row.label != "" {
			add(row.label+"  ", widget.RichTextStyle{Inline: true, TextStyle: fyne.TextStyle{Bold: true}})
		}
		if row.mark != "" {
			add("● ", widget.RichTextStyle{Inline: true, ColorName: row.mark})
		}
		text := row.value
		if row.lines != "" {
			text += "\n" + row.lines
		}
		add(text, widget.RichTextStyle{})
	}
	return segments
}

func isRemoteMedia(path string) bool {
	return strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")
}

// probeStreamDetails reads the format of the playing media, nil when it has
// none to read: a station never ends and a live capture has no file.
func (s *FyneScreen) probeStreamDetails(ctx context.Context, path string) *utils.MediaStreams {
	if _, radio := s.radioStationForURL(path); radio {
		return nil
	}
	if _, torrent := mediasource.Lookup(path); !torrent && !isRemoteMedia(path) {
		if _, err := os.Stat(path); err != nil {
			return nil
		}
	}
	streams, err := utils.GetMediaStreamsContext(ctx, s.ffmpegPath, path)
	if err != nil {
		return nil
	}
	return streams
}

// currentStreamDetails describes the running cast of path, without its probed
// source. ok is false when there is nothing to tell, as for images.
func (s *FyneScreen) currentStreamDetails() (d streamDetails, path string, ok bool) {
	s.mu.RLock()
	path, d.mediaType = s.playingMediaPath, s.castingMediaType
	s.mu.RUnlock()
	if s.castingImage() || s.rtmpServerCheck != nil && s.rtmpServerCheck.Checked {
		return d, path, false
	}
	switch s.getActiveDevice().deviceType {
	case devices.DeviceTypeAirPlay:
		media, image := s.currentAirPlayMedia()
		if media == nil || image {
			return d, path, false
		}
		d.sent, d.converted = airplaySentDetails(media)
		switch {
		case media.Decision.Burn:
			d.subtitles = lang.L("burned into the video")
		case media.SubtitleTrack >= 0:
			d.subtitles = lang.L("separate track")
		}
	case devices.DeviceTypeDLNA:
		s.dlnaQueueMu.Lock()
		server, payload := s.httpserver, s.tvdata
		s.dlnaQueueMu.Unlock()
		if payload == nil {
			return d, path, false
		}
		path = payload.MediaPath
		d.sent, d.converted = server.TranscodeInfo(payload.MediaURL)
		opts := payload.TranscodeOptionsSnapshot()
		d.reason = conversionReason(opts, s.Screencast)
		switch {
		case d.converted:
			d.subtitles, d.torrent = burnedSubtitles(opts)
		case opts.SubsPath != "":
			d.subtitles = lang.L("separate file") + subtitleFileName(opts.SubsPath)
		case !payload.HideEmbeddedSubtitles:
			// Named in text once the probe finds any.
			d.subtitles = nativeSubtitles
		}
	default:
		server := s.currentHTTPServer()
		d.sent, d.converted = server.TranscodeInfo("")
		opts, track := server.ChromecastSubtitles()
		if d.converted && opts != nil {
			d.reason = conversionReason(opts, s.Screencast)
			d.subtitles, d.torrent = burnedSubtitles(opts)
		}
		if track != "" {
			d.subtitles, d.torrent = lang.L("separate track"), track != "/subtitles.vtt"
		}
	}
	return d, path, true
}

// nativeSubtitles leaves the choice of the file's own subtitles to the device.
const nativeSubtitles = "native"

// conversionReason tells what asked for a conversion. A capture has no
// original to send.
func conversionReason(opts *utils.TranscodeOptions, screencast bool) string {
	switch {
	case screencast:
		return ""
	case opts.AudioTrack > 0:
		return fmt.Sprintf(lang.L("audio track %d was chosen"), opts.AudioTrack)
	default:
		return lang.L("Transcode is on")
	}
}

func burnedSubtitles(opts *utils.TranscodeOptions) (subtitles string, torrent bool) {
	switch {
	case opts.AudioOnly:
		return "", false
	case opts.SubsPath != "":
		return lang.L("burned into the video") + subtitleFileName(opts.SubsPath), false
	case opts.EmbeddedSubtitle != nil:
		return lang.L("burned into the video"), false
	case opts.TorrentSource != nil:
		return lang.L("burned into the video"), true
	default:
		return "", false
	}
}

// subtitleFileName is " (movie.srt)", or "" for a track extracted to a
// temporary file, whose name says nothing.
func subtitleFileName(path string) string {
	if strings.HasPrefix(path, os.TempDir()) {
		return ""
	}
	return " (" + filepath.Base(path) + ")"
}

func airplaySentDetails(media *airplaymedia.Prepared) (info utils.TranscodeInfo, converted bool) {
	if media.Speaker {
		// Speakers always get ALAC (airplay/audio.go).
		return utils.TranscodeInfo{Output: utils.MediaStreams{
			Audio: []utils.AudioStream{{Codec: "alac", Channels: 2, SampleRate: 44100}},
		}}, true
	}
	if job, ok := media.Job.(interface{ TranscodeInfo() utils.TranscodeInfo }); ok {
		info = job.TranscodeInfo()
	}
	return info, media.Form != airplaymedia.FormDirectFile && media.Form != airplaymedia.FormDirectURL
}

// content describes the cast, but for the transfer.
func (d streamDetails) content() streamDetailsContent {
	source := &utils.MediaStreams{}
	if d.source != nil {
		*source = *d.source
	} else if input := d.sent.Input; input.Video != nil || len(input.Audio) > 0 {
		source = &input
	}
	if len(d.sent.Input.Audio) > 0 {
		// The track FFmpeg reads, not the default one.
		source.Audio = d.sent.Input.Audio
	}
	sent := d.sent.Output
	var rows []streamDetailsRow
	switch {
	case !d.converted:
		sent = *source
		rows = append(rows, streamDetailsRow{mark: markOriginal, value: lang.L("Direct playback")})
	case d.sent.Copied:
		rows = append(rows, streamDetailsRow{mark: markOriginal, value: lang.L("Repackaged without re-encoding")})
	default:
		rows = append(rows, streamDetailsRow{mark: markChanged, value: lang.L("Converted by FFmpeg")})
	}
	known := !d.converted || d.sent.Known()
	stream := func(label, from, to string, kept bool) {
		row := streamDetailsRow{label: label, lines: from}
		switch {
		case from == "" && to == "":
			return
		case !known:
		case kept:
			row.mark, row.value, row.lines = markOriginal, lang.L("Original"), cmp.Or(from, to)
		case to == "":
			row.value = lang.L("not sent")
		default:
			row.mark, row.value = markChanged, lang.L("Converted")
			row.lines = strings.TrimPrefix(from+"\n→ "+to, "\n")
		}
		rows = append(rows, row)
	}
	video, audio := videoName(sent.Video), audioName(sent.Audio)
	stream(lang.L("Video"), videoName(source.Video), video, !d.converted || video != "" && d.sent.Encoder == "")
	stream(lang.L("Audio"), audioName(source.Audio), audio, !d.converted || d.sent.Copied || d.sent.AudioCopied)

	add := func(label, value string) {
		if value != "" {
			rows = append(rows, streamDetailsRow{label: label, value: value})
		}
	}
	add(lang.L("Subtitles"), d.subtitlesName())
	add(lang.L("Container"), changeName(cmp.Or(containerName(source.FormatNames), d.mediaType), containerName(sent.FormatNames)))
	var from, to string
	if source.BitRate > 0 {
		from = rateName(float64(source.BitRate) / 1e6)
	}
	if d.converted && d.sent.Bitrate > 0 {
		to = rateName(d.sent.Bitrate / 1000)
	}
	add(lang.L("Content bitrate"), changeName(from, to))
	ffmpeg := streamDetailsRow{label: "FFmpeg", value: lang.L("not in use")}
	switch {
	case d.sent.Copied:
		ffmpeg.value = lang.L("only repackages")
	case d.converted && d.sent.Encoder != "":
		ffmpeg.value = encoderName(d.sent.Encoder)
	case d.converted:
		ffmpeg.value = lang.L("converts")
	}
	if d.converted && d.reason != "" {
		ffmpeg.lines = fmt.Sprintf(lang.L("Why: %s"), d.reason)
	}
	return streamDetailsContent{rows: append(rows, ffmpeg), more: strings.Join(d.moreLines(), "\n"), rate: -1}
}

// changeName is "from → to", or the only one there is.
func changeName(from, to string) string {
	if from == "" || to == "" || from == to {
		return cmp.Or(from, to)
	}
	return from + " → " + to
}

// subtitlesName is "" while unknown.
func (d streamDetails) subtitlesName() string {
	switch {
	case d.source == nil && (d.torrent || d.subtitles == nativeSubtitles):
		return ""
	case d.torrent && !slices.ContainsFunc(d.source.Subtitles, func(s utils.SubtitleStream) bool { return !s.Bitmap }):
		return lang.L("none")
	case d.subtitles == nativeSubtitles && len(d.source.Subtitles) > 0:
		return fmt.Sprintf(lang.L("%d in the file; the TV decides whether to show subtitles"), len(d.source.Subtitles))
	case d.subtitles == "", d.subtitles == nativeSubtitles:
		return lang.L("none")
	default:
		return d.subtitles
	}
}

func (d streamDetails) moreLines() []string {
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if m := d.source; m != nil {
		if m.Duration > 0 {
			add(lang.L("Duration: %s"), utils.SecondsToClockTime(int(math.Round(m.Duration))))
		}
		if m.Size > 0 {
			add(lang.L("File size: %s"), sizeName(m.Size))
		}
	}
	if d.converted {
		if d.sent.Speed > 0 {
			add(lang.L("Conversion speed: %s"), localNumbers().Sprintf("%.1f×", d.sent.Speed))
		}
		if d.sent.Duplicated > 0 || d.sent.Dropped > 0 {
			add(lang.L("Frames repeated or dropped converting: %s"), fmt.Sprintf("%d / %d", d.sent.Duplicated, d.sent.Dropped))
		}
	}
	return append(lines, lang.L("Frames dropped by the device: not reported"))
}

// localNumbers writes decimals as the system region does: "10,6" in Chile.
var localNumbers = sync.OnceValue(func() *message.Printer {
	return message.NewPrinter(language.Make(lang.SystemLocale().String()))
})

func rateName(mbps float64) string { return localNumbers().Sprintf("%.1f Mb/s", mbps) }

func sizeName(size int64) string {
	if size >= 1e9 {
		return localNumbers().Sprintf("%.2f GB", float64(size)/1e9)
	}
	return localNumbers().Sprintf("%.1f MB", float64(size)/1e6)
}

// encoderName adds where FFmpeg's encoder runs, when its name tells.
func encoderName(encoder string) string {
	_, api, _ := strings.Cut(encoder, "_")
	switch api {
	case "nvenc", "qsv", "vaapi", "amf", "videotoolbox", "vulkan":
		return encoder + " (GPU)"
	}
	if strings.HasPrefix(encoder, "lib") {
		return encoder + " (CPU)"
	}
	return encoder
}

func videoName(v *utils.VideoStream) string {
	if v == nil {
		return ""
	}
	parts := []string{strings.TrimSpace(codecName(v.Codec) + " " + v.Profile)}
	if v.Width > 0 && v.Height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", v.Width, v.Height))
	}
	if v.FPS > 0 {
		parts = append(parts, localNumbers().Sprintf("%g fps", math.Round(v.FPS*100)/100))
	}
	switch {
	case v.DVProfile > 0:
		parts = append(parts, "Dolby Vision")
	case v.ColorTransfer == "arib-std-b67":
		parts = append(parts, "HDR (HLG)")
	case v.HDR():
		parts = append(parts, "HDR (PQ)")
	}
	return strings.Join(parts, " · ")
}

// audioName names the default track, or the first.
func audioName(tracks []utils.AudioStream) string {
	if len(tracks) == 0 {
		return ""
	}
	audio := tracks[max(0, slices.IndexFunc(tracks, func(a utils.AudioStream) bool { return a.Default }))]
	parts := []string{codecName(audio.Codec)}
	if name := channelsName(audio.Channels); name != "" {
		parts = append(parts, name)
	}
	if audio.SampleRate > 0 {
		parts = append(parts, localNumbers().Sprintf("%g kHz", float64(audio.SampleRate)/1000))
	}
	return strings.Join(parts, " · ")
}

// containerName is the usual name of ffprobe's format list, whose first entry
// stands for the family: "mov,mp4,m4a,..." and "matroska,webm".
func containerName(formats []string) string {
	if len(formats) == 0 {
		return ""
	}
	switch formats[0] {
	case "mov":
		return "MP4"
	case "matroska":
		return "MKV/WebM"
	case "mpegts":
		return "MPEG-TS"
	default:
		return strings.ToUpper(formats[0])
	}
}

func codecName(codec string) string {
	switch codec {
	case "h264":
		return "H.264"
	case "hevc":
		return "HEVC (H.265)"
	case "mpeg2video":
		return "MPEG-2"
	case "ac3":
		return "Dolby Digital (AC-3)"
	case "eac3":
		return "Dolby Digital Plus (E-AC-3)"
	case "opus", "vorbis":
		return strings.ToUpper(codec[:1]) + codec[1:]
	default:
		return strings.ToUpper(codec)
	}
}

func channelsName(channels int) string {
	switch channels {
	case 0:
		return ""
	case 1:
		return lang.L("mono")
	case 2:
		return lang.L("stereo")
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		return fmt.Sprintf(lang.L("%d channels"), channels)
	}
}
