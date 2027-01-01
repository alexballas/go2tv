package main

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	buildinfo "go2tv.app/go2tv/v3"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/internal/airplaycli"
	"go2tv.app/go2tv/v3/internal/castsubtitles"
	"go2tv.app/go2tv/v3/internal/cliartwork"
	"go2tv.app/go2tv/v3/internal/crashlog"
	"go2tv.app/go2tv/v3/internal/devicecolors"
	"go2tv.app/go2tv/v3/internal/devicelist"
	"go2tv.app/go2tv/v3/internal/gui"
	"go2tv.app/go2tv/v3/internal/interactive"
	"go2tv.app/go2tv/v3/internal/playback"
	"go2tv.app/go2tv/v3/internal/servermode"
	"go2tv.app/go2tv/v3/internal/torrentstream"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
)

var (
	version               = buildinfo.Version()
	mediaArg              = flag.String("v", "", "Path to media or .torrent file (triggers CLI mode).")
	urlArg                = flag.String("u", "", "Media URL or magnet link (triggers CLI mode).")
	torrentFileArg        = flag.Int("torrent-file", -1, "Media file index within torrent; omitted for single-media torrents.")
	subsArg               = flag.String("s", "", "Path to subtitles file (.srt, .vtt, .ass or .ssa).")
	targetPtr             = flag.String("t", "", "Device URL to cast to (from -l output).")
	transcodePtr          = flag.Bool("tc", false, "Force transcoding with ffmpeg.")
	burnSubtitlesPtr      = flag.Bool("burn-subtitles", false, "Burn subtitles into the video when transcoding for Chromecast or AirPlay (compatibility fallback).")
	noTorrentSubtitlesPtr = flag.Bool("no-torrent-subtitles", false, "Disable automatic embedded torrent subtitles.")
	listPtr               = flag.Bool("l", false, "List available devices (Smart TVs, Chromecasts and AirPlay).")
	pairPtr               = flag.Bool("pair", false, "Pair with the AirPlay device given by -t (or save its AirPlay password), then exit.")
	jsonPtr               = flag.Bool("json", false, "With -l: scan once, print devices as JSON and exit.")
	audioTrackPtr         = flag.Int("a", 0, "Audio track number to cast (from -la output). Non-default tracks stream through ffmpeg.")
	listAudioPtr          = flag.Bool("la", false, "List the audio tracks of the -v media file.")

	versionPtr    = flag.Bool("version", false, "Print version.")
	serverOptions = servermode.RegisterCLIFlags(flag.CommandLine)

	errNoCombi       = errors.New("can't combine -l with other flags")
	errJSONNeedsList = errors.New("-json requires -l and no other list flag")
	errPairTarget    = errors.New("-pair needs -t airplay://host:port")
	errPairCombi     = errors.New("can't combine -pair with -v, -u or -l")
)

type flagResults struct {
	targetURL string // Device URL (DLNA renderer, Chromecast or airplay://)
	exit      bool
	gui       bool
}

func main() {
	crash, err := crashlog.Init("go2tv")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: crash logging disabled: %v\n", err)
	}

	runErr := run(crash)
	if crash != nil {
		if err := crash.CloseClean(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to clean crash log state: %v\n", err)
		}
	}

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "Encountered error(s): %s\n", runErr)
		os.Exit(1)
	}
}

func run(crash *crashlog.Session) error {
	var (
		absMediaFile, mediaType string
		mediaFile               any
		isSeek                  bool
		localMedia              bool
		transcode               bool
	)

	exitCTX, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	flag.Parse()
	if err := serverOptions.Validate(flag.CommandLine); err != nil {
		return err
	}
	relaxedSet := false
	flag.Visit(func(f *flag.Flag) { relaxedSet = relaxedSet || f.Name == "relaxed-discovery" })
	if relaxedSet {
		devices.SetRelaxedDiscovery(serverOptions.RelaxedDiscovery)
	}
	if serverOptions.Server {
		return servermode.Run(exitCTX, serverOptions.Config(version), os.Stdout)
	}
	flagRes, err := processflags(exitCTX)
	if err != nil {
		return err
	}

	if flagRes.exit {
		return nil
	}

	if !flagRes.gui && crash != nil && crash.PreviousCrashPath() != "" {
		fmt.Fprintf(os.Stderr, "Previous crash report: %s\n", crash.PreviousCrashPath())
	}

	proto := targetProtocol(flagRes.targetURL)
	transcode = *transcodePtr
	torrentInput := strings.EqualFold(filepath.Ext(*mediaArg), ".torrent") || strings.HasPrefix(strings.ToLower(*urlArg), "magnet:")

	if *mediaArg != "" {
		mediaFile = *mediaArg
	}

	if stdinMedia() {
		*mediaArg = "-"
	}

	if *mediaArg == "-" {
		head := make([]byte, 512)
		n, err := io.ReadFull(os.Stdin, head)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}

		mediaType, err = utils.GetMimeDetailsFromBytes(head[:n])
		if err != nil {
			return err
		}

		mediaFile = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(head[:n]), os.Stdin),
			Closer: os.Stdin,
		}

		// Use a valid path-like identifier for URL construction
		absMediaFile = "stdin.stream"
	}

	if torrentInput {
		input := *mediaArg
		if input == "" {
			input = *urlArg
		}
		session, err := torrentstream.Open(exitCTX, input)
		if err != nil {
			return err
		}
		defer session.Close()
		metadataCTX, stopMetadata := context.WithTimeout(exitCTX, 2*time.Minute)
		mediaFile, err = session.SelectMedia(metadataCTX, *torrentFileArg)
		stopMetadata()
		if err != nil {
			return err
		}
	}

	if *mediaArg == "" && *urlArg != "" && !torrentInput {
		switch proto {
		case protoChromecast, protoAirPlay:
			// The receiver fetches the URL itself; no local proxy.
			mediaURL, inferredMediaType, err := utils.StreamURLWithMime(context.Background(), *urlArg)
			if err != nil {
				return err
			}
			mediaURL.Close()
			mediaType = inferredMediaType
			absMediaFile = *urlArg

			if utils.IsHLSStream(*urlArg, mediaType) {
				transcode = false
			}
		default:
			preparedMedia, inferredMediaType, err := utils.PrepareURLMedia(context.Background(), *urlArg)
			if err != nil {
				return err
			}
			mediaType = inferredMediaType

			mediaFile = preparedMedia

			if utils.IsHLSStream(*urlArg, mediaType) {
				transcode = false
			}
		}
	}

	if proto == protoChromecast && *mediaArg == "" && *urlArg != "" && !torrentInput {
		transcode = playback.ChromecastTranscodeEnabled(transcode, *urlArg, mediaType)
	}

	if flagRes.gui {
		if relaxedSet {
			gui.SetRelaxedDiscoveryOverride(serverOptions.RelaxedDiscovery)
		}
		scr := gui.NewFyneScreen(version, crash)
		gui.Start(exitCTX, scr)
		return nil
	}

	switch t := mediaFile.(type) {
	case string:
		localMedia = true
		absMediaFile, err = filepath.Abs(t)
		if err != nil {
			return err
		}

		mediaFile = absMediaFile
		mediaType, err = utils.GetMimeDetailsFromPath(absMediaFile)
		if err != nil {
			return err
		}

		if !transcode {
			isSeek = true
		}
	case io.ReadCloser, []byte:
		// Only set absMediaFile if not already set (stdin case already set it to "stdin.stream")
		if absMediaFile == "" {
			absMediaFile = *urlArg
		}
	}

	absSubtitlesFile, err := filepath.Abs(*subsArg)
	if err != nil {
		return err
	}
	if *subsArg == "" {
		absSubtitlesFile = ""
	}

	// Get ffmpeg path for transcoding
	ffmpegPath, ffmpegErr := utils.ResolveFFmpegPath(serverOptions.FFmpegPath)
	audio, err := playback.ResolveCLIAudioTrack(exitCTX, *audioTrackPtr, ffmpegPath, ffmpegErr, absMediaFile, mediaType, localMedia)
	if err != nil {
		return err
	}
	// AirPlay remuxes a chosen audio track; only -tc forces its transcode.
	airplayTranscode := transcode
	if audio.Track > 0 {
		transcode, isSeek = true, false
	}
	if transcode {
		if ffmpegErr != nil {
			return fmt.Errorf("resolve ffmpeg: %w", ffmpegErr)
		}
		if err := utils.CheckFFmpegContext(exitCTX, ffmpegPath); err != nil {
			return fmt.Errorf("check ffmpeg: %w", err)
		}
	}

	externalURL := *mediaArg == "" && *urlArg != "" && !torrentInput
	switch proto {
	case protoChromecast:
		return runChromecastCLI(exitCTX, cancel, flagRes.targetURL, absMediaFile, mediaFile, mediaType, absSubtitlesFile, ffmpegPath, transcode, externalURL, audio)
	case protoAirPlay:
		scr, err := interactive.InitAirPlayScreen(cancel)
		if err != nil {
			return err
		}
		cfg := airplayConfig(exitCTX, flagRes.targetURL, absMediaFile, mediaFile, mediaType, absSubtitlesFile, cmp.Or(ffmpegPath, serverOptions.FFmpegPath), airplayTranscode, externalURL, audio)
		return airplaycli.Run(exitCTX, cfg, scr)
	}

	scr, err := interactive.InitTcellNewScreen(cancel)
	if err != nil {
		return err
	}

	tvdata, err := soapcalls.NewTVPayload(&soapcalls.Options{
		Ctx:              exitCTX,
		DMR:              flagRes.targetURL,
		Media:            absMediaFile,
		Subs:             absSubtitlesFile,
		Mtype:            mediaType,
		Transcode:        transcode,
		Seek:             isSeek,
		FFmpegPath:       ffmpegPath,
		FFmpegSubsPath:   absSubtitlesFile,
		TorrentSource:    castsubtitles.TorrentSource(absMediaFile, !*noTorrentSubtitlesPtr),
		FFmpegSeek:       0,
		FFmpegAudioTrack: audio.Track,
	})
	if err != nil {
		return err
	}
	// Local transcodes need the source length for restart-based skips.
	if transcode && localMedia {
		if duration, err := utils.DurationForMediaSecondsContext(exitCTX, ffmpegPath, absMediaFile); err == nil {
			tvdata.MediaDuration = duration
		}
	}
	scr.AudioLabel = audio.Label

	s := httphandlers.NewServer(tvdata.ListenAddress())
	defer s.StopServer()
	tvdata.Metadata.Artwork = cliartwork.Prepare(s, absMediaFile, tvdata.ListenAddress(), localMedia)
	serverStarted := make(chan error)

	// We pass the tvdata here as we need the callback handlers to be able to react
	// to the different media renderer states.
	go func() {
		s.StartServer(serverStarted, mediaFile, absSubtitlesFile, tvdata, scr)
	}()

	// Wait for HTTP server to properly initialize
	if err := <-serverStarted; err != nil {
		return err
	}

	interExit := make(chan error)
	go scr.InterInit(tvdata, interExit)

	select {
	case e := <-interExit:
		return e
	case <-exitCTX.Done():
	}

	return nil
}

func runChromecastCLI(ctx context.Context, cancel context.CancelFunc, deviceURL, mediaPath string, mediaFile any, mediaType, subsPath, ffmpegPath string, transcode, externalURL bool, audio playback.AudioChoice) error {
	if externalURL {
		transcode = playback.ChromecastExternalURLPolicy(mediaPath, mediaType, transcode, subsPath).Transcode
	} else {
		transcode = playback.ChromecastTranscodeEnabled(transcode, mediaPath, mediaType)
	}

	// Create Chromecast client
	client, err := castprotocol.NewCastClient(deviceURL)
	if err != nil {
		return fmt.Errorf("chromecast init: %w", err)
	}

	if err := client.Connect(); err != nil {
		_ = client.Close(false)
		return fmt.Errorf("chromecast connect: %w", err)
	}
	defer client.Close(true)

	// Create TranscodeOptions if transcoding enabled
	var tcOpts *utils.TranscodeOptions
	var mediaDuration float64
	sourceType := mediaType
	var hlsURL string
	if transcode {
		// Get actual media duration from ffprobe (Chromecast can't detect it for transcoded streams)
		// Only works for file paths, not streams
		if _, isStream := mediaFile.(io.ReadCloser); !isStream && !externalURL {
			if duration, err := utils.DurationForMediaSecondsContext(ctx, ffmpegPath, mediaPath); err == nil {
				mediaDuration = duration
			}
		}

		tcOpts = &utils.TranscodeOptions{
			FFmpegPath:   ffmpegPath,
			SeekSeconds:  0,
			SubtitleSize: utils.SubtitleSizeMedium,
			LogOutput:    nil, // CLI uses stdout
			AudioTrack:   audio.Track,
		}
		// Update content type for transcoded output
		mediaType = "video/mp4"
	}

	mediaURL := mediaPath
	subtitleURL := ""
	torrentSubtitleURL := ""
	subtitlesPath, hasSubtitles := playback.ChromecastSubtitlePath(subsPath)
	needsMediaServer := !externalURL || transcode
	needsLocalServer := needsMediaServer || (hasSubtitles && !(transcode && *burnSubtitlesPtr))
	var httpServer *httphandlers.HTTPserver
	var whereToListen string
	mediaMetadata := metadata.Media{Title: mediaPath}

	if needsLocalServer {
		var releaseListen func()
		var err error
		whereToListen, releaseListen, err = utils.ReserveListenAddress(deviceURL)
		if err != nil {
			return fmt.Errorf("chromecast listen addr: %w", err)
		}
		defer releaseListen()

		httpServer = httphandlers.NewServer(whereToListen)
		defer httpServer.StopServer()
		_, localMedia := mediaFile.(string)
		mediaMetadata.Artwork = cliartwork.Prepare(httpServer, mediaPath, whereToListen, localMedia)

		captions, err := castsubtitles.Register(httpServer, whereToListen, mediaPath, subtitlesPath, castsubtitles.Options{
			FFmpegPath: ffmpegPath,
			Transcoded: transcode, BurnSubtitles: *burnSubtitlesPtr,
			AutomaticTorrent: !externalURL && !*noTorrentSubtitlesPtr,
		})
		if err != nil {
			return err
		}
		subtitleURL, torrentSubtitleURL = captions.SubtitleURL, captions.TorrentSubtitleURL
		if tcOpts != nil {
			tcOpts.SubsPath = captions.BurnPath
			tcOpts.TorrentSource = captions.BurnSource
		}

		serverStarted := make(chan error)
		if needsMediaServer {
			mediaFilename := "/" + utils.ConvertFilename(mediaPath)
			mediaURL = utils.ListenBaseURL(whereToListen) + mediaFilename

			if stream, isStream := mediaFile.(io.ReadCloser); isStream {
				httpServer.AddHandler(mediaFilename, nil, tcOpts, stream)

				go func() {
					httpServer.StartServing(serverStarted)
				}()
			} else if externalURL {
				stream, err := utils.StreamURL(context.Background(), mediaPath)
				if err != nil {
					return fmt.Errorf("chromecast stream url: %w", err)
				}
				httpServer.AddHandler(mediaFilename, nil, tcOpts, stream)

				go func() {
					httpServer.StartServing(serverStarted)
				}()
			} else {
				go func() {
					httpServer.StartSimpleServerWithTranscode(serverStarted, mediaPath, tcOpts)
				}()
			}
		} else {
			go func() {
				httpServer.StartServing(serverStarted)
			}()
		}

		if err := <-serverStarted; err != nil {
			return fmt.Errorf("chromecast server: %w", err)
		}

		// Seekable video transcodes are VOD HLS: the receiver reads the
		// duration from the playlist and seeks natively.
		hlsURL = httpServer.StartChromecastHLS(utils.ChromecastHLSCandidate{
			Media: mediaFile, MediaType: sourceType, Transcode: transcode, External: externalURL, Duration: mediaDuration,
		}, tcOpts, 0)
	}

	// Init interactive screen
	scr, err := interactive.InitChromecastScreen(cancel)
	if err != nil {
		return err
	}
	scr.Client = client
	scr.AudioLabel = audio.Label
	// Progressive local transcodes restart at the target; the receiver
	// cannot seek them. It seeks HLS natively.
	if _, local := mediaFile.(string); hlsURL == "" && local && transcode && httpServer != nil && mediaDuration > 0 {
		scr.Duration = mediaDuration
		scr.Restart = func(seconds int) error {
			// Reuse the serving address; a fresh pick skips our own busy port.
			captions, err := castsubtitles.Register(httpServer, whereToListen, mediaPath, subtitlesPath, castsubtitles.Options{
				FFmpegPath: ffmpegPath,
				Transcoded: true, BurnSubtitles: *burnSubtitlesPtr,
				AutomaticTorrent: !*noTorrentSubtitlesPtr,
				SeekSeconds:      seconds,
			})
			if err != nil {
				return fmt.Errorf("chromecast restart captions: %w", err)
			}
			httpServer.AddHandler("/"+utils.ConvertFilename(mediaPath), nil, &utils.TranscodeOptions{
				FFmpegPath: ffmpegPath, SeekSeconds: seconds, SubtitleSize: utils.SubtitleSizeMedium,
				SubsPath: captions.BurnPath, TorrentSource: captions.BurnSource,
				AudioTrack: audio.Track,
			}, mediaPath)
			return client.LoadMediaOnExisting(castprotocol.LoadRequest{
				MediaURL: mediaURL, ContentType: mediaType, Metadata: mediaMetadata, Duration: mediaDuration,
				SubtitleURL: captions.SubtitleURL, TorrentSubtitleURL: captions.TorrentSubtitleURL,
			})
		}
	}

	// Load media (async)
	// Status from a session this LOAD replaces must not count as playback.
	scr.LoadStarted()
	loadErr := make(chan error, 1)
	go func() {
		// Use LIVE stream type for URL/stdin streams to avoid ~30s buffering delay
		_, isStream := mediaFile.(io.ReadCloser)
		req := castprotocol.LoadRequest{
			MediaURL:           mediaURL,
			ContentType:        mediaType,
			Metadata:           mediaMetadata,
			StartTime:          0,
			Duration:           mediaDuration,
			SubtitleURL:        subtitleURL,
			TorrentSubtitleURL: torrentSubtitleURL,
			Live:               externalURL || isStream,
		}
		req = req.WithHLS(hlsURL)
		err := client.LoadMedia(req)
		scr.LoadSent(err == nil)
		if err != nil {
			// Exit instead of waiting on a status that never comes.
			loadErr <- fmt.Errorf("chromecast load: %w", err)
			scr.Abort()
		}
	}()

	interExit := make(chan error)
	go scr.InterInit(mediaPath, interExit)

	select {
	case e := <-interExit:
		return e
	case <-ctx.Done():
	}

	select {
	case err := <-loadErr:
		return err
	default:
	}
	// A receiver going idle on an encoder failure is not a clean stop.
	if httpServer != nil {
		if err := httpServer.TranscodeStatus("").Err; err != nil {
			return fmt.Errorf("chromecast transcode: %w", err)
		}
	}
	return nil
}

// castProtocol is the stack a -t target is cast with.
type castProtocol int

const (
	protoDLNA castProtocol = iota
	protoChromecast
	protoAirPlay
)

// targetProtocol picks the stack by scheme (airplay://) before port
// (Chromecast :8009); everything else is a DLNA renderer.
func targetProtocol(target string) castProtocol {
	switch {
	case devices.IsAirPlayURL(target):
		return protoAirPlay
	case devices.IsChromecastURL(target):
		return protoChromecast
	default:
		return protoDLNA
	}
}

// airplayConfig builds the AirPlay cast of the resolved CLI media.
func airplayConfig(ctx context.Context, target, mediaPath string, mediaFile any, mediaType, subsPath, ffmpegPath string, transcode, externalURL bool, audio playback.AudioChoice) airplaycli.Config {
	cfg := airplaycli.Config{
		Target:       target,
		Name:         airplaycli.Discover(ctx, target),
		MediaPath:    mediaPath,
		MediaType:    mediaType,
		SubtitlePath: subsPath,
		Transcode:    transcode,
		Burn:         *burnSubtitlesPtr,
		AudioTrack:   audio.Track,
		AudioLabel:   audio.Label,
		FFmpegPath:   ffmpegPath,
		Store:        devicelist.DefaultAirPlayStore(),
		Out:          os.Stdout,
	}
	switch {
	case externalURL:
		cfg.MediaPath, cfg.MediaURL = "", mediaPath
		cfg.Live = utils.IsEndlessStream(ctx, mediaPath, mediaType)
	default:
		cfg.TorrentSource = castsubtitles.TorrentSource(mediaPath, !*noTorrentSubtitlesPtr)
	}
	if stream, ok := mediaFile.(io.ReadCloser); ok {
		cfg.Stdin = stream // airplaycli.Run closes it
	}
	return cfg
}

// checkPairFlags validates -pair: an airplay://host:port target and no
// media or list flags.
func checkPairFlags() error {
	switch {
	case *mediaArg != "" || *urlArg != "" || *listPtr:
		return errPairCombi
	case !devices.IsAirPlayURL(*targetPtr):
		return errPairTarget
	}
	if _, err := devices.AirPlayHTTPAddr(*targetPtr); err != nil {
		return fmt.Errorf("checkPairFlags: %w", err)
	}
	return nil
}

// pairFlagFunction pairs with the -t receiver and saves the credentials
// where the CLI, GUI and server mode find them.
func pairFlagFunction(ctx context.Context) error {
	if err := checkPairFlags(); err != nil {
		return fmt.Errorf("checkflags error: %w", err)
	}
	path, err := airplaycreds.DefaultPath()
	if err != nil {
		return fmt.Errorf("pairFlagFunction: %w", err)
	}
	airplaycli.Discover(ctx, *targetPtr) // primes the mDNS cache Pair takes the name and pairing mode from
	return airplaycli.Pair(ctx, *targetPtr, airplaycreds.NewFileStore(path), os.Stdout)
}

type Device struct {
	Model string
	URL   string
	Type  string
	// Note follows the URL, e.g. the pairing hint of AirPlay receivers.
	Note string
}

type refreshMsg []Device

type listDevicesModel struct {
	devices []Device
}

var (
	previousList []Device
	// listStore is read on every refresh, so a pairing made meanwhile shows.
	listStore = sync.OnceValue(devicelist.DefaultAirPlayStore)
)

// listDevice is how -l shows dev; AirPlay gets the airplay:// URL -t takes.
func listDevice(dev devices.Device) Device {
	d := Device{Model: dev.Name, URL: dev.Addr, Type: dev.Type}
	if dev.Type == devices.DeviceTypeAirPlay {
		d.URL = devices.AirPlayTargetURL(dev.Addr)
		d.Note = devicelist.AirPlayNote(listStore(), dev, "go2tv")
	}
	return d
}

func checkDevices() tea.Cmd {
	return func() tea.Msg {
		deviceList, _ := devices.LoadAllDevices()

		var rMsg refreshMsg
		for _, dev := range deviceList {
			rMsg = append(rMsg, listDevice(dev))
		}

		for _, old := range previousList {
			if slices.ContainsFunc(rMsg, func(d Device) bool { return d.URL == old.URL }) {
				continue
			}
			// AirPlay expiry is discovery's; a TCP check could wake a
			// receiver asleep behind the Bonjour Sleep Proxy.
			if old.Type == devices.DeviceTypeAirPlay {
				continue
			}
			if oldAddress, err := url.Parse(old.URL); err == nil && utils.HostPortIsAlive(oldAddress.Host) {
				rMsg = append(rMsg, old)
			}
		}

		slices.SortFunc(rMsg, func(a, b Device) int {
			return cmp.Or(
				cmp.Compare(devices.TypeRank(a.Type), devices.TypeRank(b.Type)), cmp.Compare(a.Type, b.Type),
				strings.Compare(a.Model, b.Model),
			)
		})

		previousList = rMsg
		return rMsg
	}
}

func (m listDevicesModel) Init() tea.Cmd {
	devices.StartDiscovery(context.Background())
	return checkDevices()
}

func (m listDevicesModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		if msg.String() == "q" {
			return m, tea.Quit
		}

	case refreshMsg:
		m.devices = msg
		return m, tea.Tick(time.Second*2, func(t time.Time) tea.Msg {
			return checkDevices()()
		})
	}

	return m, nil
}

var (
	chromecastTag = deviceTagStyle(devices.DeviceTypeChromecast)
	dlnaTag       = deviceTagStyle(devices.DeviceTypeDLNA)
	airplayTag    = deviceTagStyle(devices.DeviceTypeAirPlay)
)

func deviceTagStyle(deviceType string) lipgloss.Style {
	palette := devicecolors.DarkPalette(deviceType)
	return lipgloss.NewStyle().
		Foreground(lipgloss.Color(devicecolors.Hex(palette.Text))).
		Background(lipgloss.Color(devicecolors.Hex(palette.Fill))).
		Bold(true)
}

func typeTag(t string) string {
	switch strings.ToLower(t) {
	case "chromecast":
		return chromecastTag.Render("Chromecast")
	case "dlna":
		return dlnaTag.Render("DLNA")
	case "airplay":
		return airplayTag.Render("AirPlay")
	default:
		return t
	}
}

func (m listDevicesModel) View() string {
	var s strings.Builder
	s.WriteString("Scanning devices... (q to quit)\n\n")
	for _, dev := range m.devices {
		s.WriteString("• " + dev.Model + " " + typeTag(dev.Type) + " [" + dev.URL + "]" + dev.Note + "\n")
	}
	return s.String()
}

func listFlagFunction(ctx context.Context) error {
	flagsEnabled := 0
	flag.Visit(func(f *flag.Flag) {
		if f.Name != "relaxed-discovery" && f.Name != "json" {
			flagsEnabled++
		}
	})

	if flagsEnabled > 1 {
		return errNoCombi
	}

	if *jsonPtr {
		hidden, err := devicelist.WriteJSON(ctx, os.Stdout)
		devicelist.WriteHiddenNotice(os.Stderr, hidden)
		return err
	}

	p := tea.NewProgram(listDevicesModel{})
	_, err := p.Run()

	// Printed after the full-screen list exits so it cannot garble it.
	devicelist.WriteHiddenNotice(os.Stderr, devices.HiddenSSDPLocations())

	return err
}

func processflags(ctx context.Context) (*flagResults, error) {
	res := &flagResults{}
	if checkVerflag() {
		res.exit = true
		return res, nil
	}

	if *jsonPtr && (!*listPtr || *listAudioPtr) {
		return nil, fmt.Errorf("checkflags error: %w", errJSONNeedsList)
	}

	if *pairPtr {
		res.exit = true
		return res, pairFlagFunction(ctx)
	}

	if checkGUI() {
		res.gui = true
		return res, nil
	}

	if *listAudioPtr {
		res.exit = true
		return res, listAudioTracks()
	}

	if err := checkTCflag(); err != nil {
		return nil, fmt.Errorf("checkflags error: %w", err)
	}

	if err := checkTflag(res); err != nil {
		return nil, fmt.Errorf("checkflags error: %w", err)
	}

	list, err := checkLflag(ctx)
	if err != nil {
		return nil, fmt.Errorf("checkflags error: %w", err)
	}

	if list {
		res.exit = true
		return res, nil
	}

	if err := checkVflag(); err != nil {
		return nil, fmt.Errorf("checkflags error: %w", err)
	}

	if err := checkSflag(); err != nil {
		return nil, fmt.Errorf("checkflags error: %w", err)
	}

	return res, nil
}

func checkVflag() error {
	if !*listPtr && *urlArg == "" {
		if _, err := os.Stat(*mediaArg); os.IsNotExist(err) && !stdinMedia() {
			return fmt.Errorf("checkVflags error: %w", err)
		}

		if *targetPtr == "" {
			return fmt.Errorf("checkVflags error: %w", errors.New("no target device specified with -t flag"))
		}
	}

	return nil
}

func checkSflag() error {
	if *subsArg != "" {
		if _, err := os.Stat(*subsArg); os.IsNotExist(err) {
			return fmt.Errorf("checkSflags error: %w", err)
		}
		return nil
	}

	// The checkVflag should happen before checkSflag so we're safe to call
	// *mediaArg here. If *subsArg is empty, try to automatically find the
	// srt from the media file filename.
	*subsArg = (*mediaArg)[0:len(*mediaArg)-
		len(filepath.Ext(*mediaArg))] + ".srt"
	if _, err := os.Stat(*subsArg); os.IsNotExist(err) {
		*subsArg = ""
	}

	return nil
}

func checkTCflag() error {
	if *transcodePtr {
		if *urlArg != "" {
			return nil
		}

		_, err := utils.ResolveFFmpegPath(serverOptions.FFmpegPath)
		if err != nil {
			return fmt.Errorf("checkTCflag parse error: %w", err)
		}
	}

	return nil
}

func checkTflag(res *flagResults) error {
	if *targetPtr != "" {
		// Validate URL before proceeding.
		_, err := url.ParseRequestURI(*targetPtr)
		if err != nil {
			return fmt.Errorf("checkTflag parse error: %w", err)
		}
		if devices.IsAirPlayURL(*targetPtr) {
			if _, err := devices.AirPlayHTTPAddr(*targetPtr); err != nil {
				return fmt.Errorf("checkTflag: %w", err)
			}
		}

		res.targetURL = *targetPtr
	}

	return nil
}

func checkLflag(ctx context.Context) (bool, error) {
	if *listPtr {
		if err := listFlagFunction(ctx); err != nil {
			return false, fmt.Errorf("checkLflag error: %w", err)
		}
		return true, nil
	}

	return false, nil
}

func checkVerflag() bool {
	if *versionPtr && os.Args[1] == "-version" {
		fmt.Printf("Go2TV Version: %s\n", version)
		return true
	}
	return false
}

func checkGUI() bool {
	return *mediaArg == "" && !*listPtr && *urlArg == "" && !checkStdin()
}

// stdinMedia reports whether stdin is the media: -v -, or piped stdin with no
// -v or -u. A non-TTY stdin under a pipe or service manager must not shadow
// -u or a -v file.
func stdinMedia() bool {
	switch {
	case *mediaArg == "-":
		return true
	case *mediaArg != "" || *urlArg != "":
		return false
	}
	return checkStdin()
}

func checkStdin() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	stat, _ := os.Stdin.Stat()
	return (stat.Mode() & os.ModeCharDevice) == 0
}

func listAudioTracks() error {
	ffmpegPath, err := utils.ResolveFFmpegPath(serverOptions.FFmpegPath)
	if err != nil {
		return fmt.Errorf("listAudioTracks: %w", err)
	}
	return playback.PrintAudioTracks(context.Background(), os.Stdout, ffmpegPath, *mediaArg)
}
