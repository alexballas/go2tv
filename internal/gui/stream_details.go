//go:build !(android || ios)

package gui

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/refyne/v2/lang"
	"github.com/alexballas/refyne/v2/theme"
	"github.com/alexballas/refyne/v2/widget"

	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/utils"
)

const streamDetailsInterval = time.Second

// streamDetailsView is the card showing the format of the running cast. Its
// fields belong to the UI thread.
type streamDetailsView struct {
	card *widget.Card
	text *widget.RichText
	stop context.CancelFunc
}

// streamDetails is what one cast sends. Go2TV cannot see what the device
// decodes, only what it is given.
type streamDetails struct {
	source    *utils.MediaStreams // nil until known
	mediaType string              // stands in for an unknown source sent as-is
	converted bool
	sent      utils.TranscodeInfo
}

func newStreamDetailsView() *streamDetailsView {
	text := widget.NewRichText()
	text.Wrapping = fyne.TextWrapWord
	card := widget.NewCard(lang.L("Stream Details"), "", text)
	card.Hide()
	return &streamDetailsView{card: card, text: text}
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
	shown := ""
	for {
		if text := s.streamDetailsMarkup(ctx, &probe); text != shown {
			shown = text
			fyne.Do(func() {
				if ctx.Err() == nil {
					view.show(text)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// streamDetailsProbe keeps the format of the last media probed.
type streamDetailsProbe struct {
	path   string
	source *utils.MediaStreams
}

// streamDetailsMarkup is the text for what plays now, "" for none. It probes
// media once, when the cast moves on to it.
func (s *FyneScreen) streamDetailsMarkup(ctx context.Context, probe *streamDetailsProbe) string {
	details, path, ok := s.currentStreamDetails()
	if ok && path != probe.path {
		*probe = streamDetailsProbe{path: path}
		// FFmpeg already describes a URL it converts: do not open it twice.
		if !details.converted || !isRemoteMedia(path) {
			probe.source = s.probeStreamDetails(ctx, path)
			// The probe takes time: the cast may be another one by now.
			details, path, ok = s.currentStreamDetails()
		}
	}
	if !ok {
		return ""
	}
	if path == probe.path {
		details.source = probe.source
	}
	return details.markup()
}

// show renders lines of markup; "# " starts a heading. Empty hides the card.
func (v *streamDetailsView) show(markup string) {
	if markup == "" {
		v.card.Hide()
		return
	}
	v.text.Segments = nil
	for block := range strings.SplitSeq(markup, "\n# ") {
		heading, body, _ := strings.Cut(strings.TrimPrefix(block, "# "), "\n")
		v.text.Segments = append(v.text.Segments,
			&widget.TextSegment{Text: heading, Style: widget.RichTextStyle{TextStyle: fyne.TextStyle{Bold: true}, SizeName: theme.SizeNameCaptionText}},
			&widget.TextSegment{Text: body, Style: widget.RichTextStyle{SizeName: theme.SizeNameCaptionText}})
	}
	v.text.Refresh()
	v.card.Show()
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
	case devices.DeviceTypeDLNA:
		s.dlnaQueueMu.Lock()
		server, payload := s.httpserver, s.tvdata
		s.dlnaQueueMu.Unlock()
		if payload == nil {
			return d, path, false
		}
		path = payload.MediaPath
		d.sent, d.converted = server.TranscodeInfo(payload.MediaURL)
	default:
		d.sent, d.converted = s.currentHTTPServer().TranscodeInfo("")
	}
	return d, path, true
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

// markup is the text of the card, see streamDetailsView.show.
func (d streamDetails) markup() string {
	source := d.source
	switch input := d.sent.Input; {
	case source == nil && (input.Video != nil || len(input.Audio) > 0):
		source = &input
	case source != nil && len(input.Audio) > 0:
		// The track FFmpeg reads, not the default one.
		used := *source
		used.Audio = input.Audio
		source = &used
	}
	var original []string
	switch {
	case source != nil:
		original = streamLines(source)
	case d.mediaType != "":
		original = []string{d.mediaType}
	}
	if !d.converted {
		return strings.Join(append([]string{"# " + lang.L("Sent without conversion")}, original...), "\n")
	}
	var lines []string
	if len(original) > 0 {
		lines = append(append(lines, "# "+lang.L("Original")), original...)
	}
	heading := lang.L("Sent, converted by FFmpeg")
	if d.sent.Copied {
		heading = lang.L("Sent, repackaged without re-encoding")
	}
	lines = append(lines, "# "+heading)
	if d.sent.Known() {
		lines = append(lines, streamLines(&d.sent.Output)...)
	}
	var work []string
	if d.sent.Encoder != "" {
		work = append(work, d.sent.Encoder)
	}
	if d.sent.Bitrate > 0 {
		work = append(work, fmt.Sprintf("%.1f Mb/s", d.sent.Bitrate/1000))
	}
	if d.sent.Speed > 0 {
		work = append(work, fmt.Sprintf(lang.L("speed %.1f×"), d.sent.Speed))
	}
	if len(work) > 0 {
		lines = append(lines, strings.Join(work, " · "))
	}
	return strings.Join(lines, "\n")
}

// streamLines names container, video and audio, a line each.
func streamLines(m *utils.MediaStreams) []string {
	var lines []string
	if name := containerName(m.FormatNames); name != "" {
		lines = append(lines, name)
	}
	if v := m.Video; v != nil {
		parts := []string{strings.TrimSpace(codecName(v.Codec) + " " + v.Profile)}
		if v.Width > 0 && v.Height > 0 {
			parts = append(parts, fmt.Sprintf("%d×%d", v.Width, v.Height))
		}
		if v.FPS > 0 {
			parts = append(parts, fmt.Sprintf("%g fps", math.Round(v.FPS*100)/100))
		}
		switch {
		case v.DVProfile > 0:
			parts = append(parts, "Dolby Vision")
		case v.ColorTransfer == "arib-std-b67":
			parts = append(parts, "HDR (HLG)")
		case v.HDR():
			parts = append(parts, "HDR (PQ)")
		}
		lines = append(lines, strings.Join(parts, " · "))
	}
	if len(m.Audio) == 0 {
		return lines
	}
	audio := m.Audio[0]
	if i := slices.IndexFunc(m.Audio, func(a utils.AudioStream) bool { return a.Default }); i >= 0 {
		audio = m.Audio[i]
	}
	parts := []string{codecName(audio.Codec)}
	if name := channelsName(audio.Channels); name != "" {
		parts = append(parts, name)
	}
	if audio.SampleRate > 0 {
		parts = append(parts, fmt.Sprintf("%g kHz", float64(audio.SampleRate)/1000))
	}
	return append(lines, strings.Join(parts, " · "))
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
