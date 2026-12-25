//go:build linux && !android

package gui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexballas/refyne/v2"
	"github.com/alexballas/tunetag"
	"go2tv.app/go2tv/v3/internal/mediaartwork"
	"go2tv.app/go2tv/v3/internal/mediamodel"
	"go2tv.app/go2tv/v3/internal/mpris"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/utils"
)

type guiMPRIS struct {
	screen  *FyneScreen
	service *mpris.Service
	dir     string
	lock    *os.File
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	last    mpris.Snapshot
	closed  bool
	once    sync.Once
}

func startMPRIS(screen *FyneScreen) mprisBridge {
	ctx, cancel := context.WithCancel(context.Background())
	m := &guiMPRIS{screen: screen, ctx: ctx, cancel: cancel, last: mpris.Snapshot{Volume: 1}}
	service, err := mpris.Start(mpris.Controls{
		Play:      func() { go playAction(screen) },
		Pause:     func() { go playAction(screen) },
		Stop:      func() { go stopAction(screen) },
		Next:      func() { fyne.Do(func() { skipNextAction(screen) }) },
		Previous:  func() { fyne.Do(func() { skipPreviousAction(screen) }) },
		Seek:      func(position int64) { go m.seek(position) },
		SetVolume: func(volume float64) { go m.setVolume(volume) },
		SetLoop: func(status string) {
			fyne.Do(func() {
				if screen.LoopSelectedCheck != nil {
					screen.LoopSelectedCheck.SetChecked(status == "Track")
				}
				if screen.NextMediaCheck != nil {
					screen.NextMediaCheck.SetChecked(status == "Playlist")
				}
				m.refresh()
			})
		},
	})
	if err != nil {
		cancel()
		return nil
	} // Session bus is optional on Linux desktops.
	m.service = service
	m.dir, m.lock, err = mprisArtworkDir()
	if err != nil {
		cancel()
		_ = service.Close()
		return nil
	}
	return m
}

// mprisArtLock marks an artwork dir as owned by a running instance. flock
// works across Flatpak PID namespaces and drops when the process dies.
const mprisArtLock = ".lock"

// mprisStaleGrace protects a dir another instance created but has not
// locked yet.
const mprisStaleGrace = time.Minute

// mprisArtworkDir creates a locked per-instance artwork dir and removes dirs
// left by instances that exited without cleanup (signal, crash).
func mprisArtworkDir() (string, *os.File, error) {
	parent, prefix := os.TempDir(), "go2tv-mpris-art-"
	if os.Getenv("FLATPAK_ID") == mpris.AppID {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", nil, fmt.Errorf("mprisArtworkDir: %w", err)
		}
		parent, prefix = filepath.Join(cache, "go2tv"), "mpris-art-"
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", nil, fmt.Errorf("mprisArtworkDir: %w", err)
		}
	}
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return "", nil, fmt.Errorf("mprisArtworkDir: %w", err)
	}
	lock, err := lockMPRISArtworkDir(dir, true)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("mprisArtworkDir: %w", err)
	}
	removeStaleMPRISArtworkDirs(parent, prefix, dir)
	return dir, lock, nil
}

// lockMPRISArtworkDir creates the lock only for a new dir, so probing a
// dir that has none reports os.ErrNotExist.
func lockMPRISArtworkDir(dir string, create bool) (*os.File, error) {
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	f, err := os.OpenFile(filepath.Join(dir, mprisArtLock), flag, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func removeStaleMPRISArtworkDirs(parent, prefix, own string) {
	matches, _ := filepath.Glob(filepath.Join(parent, prefix+"*"))
	for _, dir := range matches {
		if dir == own {
			continue
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		lock, err := lockMPRISArtworkDir(dir, false)
		switch {
		case err == nil:
			_ = os.RemoveAll(dir)
			_ = lock.Close()
		case errors.Is(err, os.ErrNotExist) && time.Since(info.ModTime()) > mprisStaleGrace:
			// Unlocked dir from an older go2tv, or one whose owner died
			// before locking.
			_ = os.RemoveAll(dir)
		}
	}
}

func (m *guiMPRIS) close() {
	m.once.Do(func() {
		if m.cancel != nil {
			m.cancel()
		}
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		_ = m.service.Close()
		_ = os.RemoveAll(m.dir)
		if m.lock != nil {
			_ = m.lock.Close()
		}
	})
}

func (m *guiMPRIS) refresh() {
	fyne.Do(func() {
		s := m.screen
		state := s.getScreenState()
		if state != "Playing" && state != "Paused" {
			state = "Stopped"
		}
		path := mprisMediaPath(s)
		current, duration := bindingSeconds(s.CurrentPos), bindingSeconds(s.EndPos)
		active := state == "Playing" || state == "Paused"
		if !active {
			current, duration = 0, 0
		}
		v := mpris.Snapshot{Status: state, Path: path, PositionUS: current * 1_000_000, LengthUS: duration * 1_000_000}
		v.CanPlay = s.getScreenState() != "Waiting" && path != "" &&
			(s.selectedDevice.addr != "" || s.getActiveDevice().addr != "") && !s.renderGate.remoteLeaseHeld() &&
			(active || (!s.chromecastProbePending.Load() && !s.airplayCompatibilityPending()))
		v.CanPause = active && !strings.HasPrefix(s.castingMediaType, "image/") && !s.Screencast
		v.CanSeek = active && duration > 0 && !strings.HasPrefix(s.castingMediaType, "image/") && !s.Screencast
		v.CanNext = active && s.SkipNextButton != nil && !s.SkipNextButton.Disabled() && !s.renderGate.remoteLeaseHeld()
		v.CanPrevious = active && s.SkipPreviousButton != nil && !s.SkipPreviousButton.Disabled() && !s.renderGate.remoteLeaseHeld()
		v.LoopStatus = "None"
		if s.Medialoop {
			v.LoopStatus = "Track"
		} else if s.NextMediaCheck != nil && s.NextMediaCheck.Checked {
			v.LoopStatus = "Playlist"
		}
		if path != "" {
			v.Name = metadata.StripBidiControls(filepath.Base(path))
			if strings.Contains(path, "://") {
				v.URL = path
			} else if abs, err := filepath.Abs(path); err == nil {
				v.URL = (&url.URL{Scheme: "file", Path: abs}).String()
			}
		}
		station, song, artwork, radio := s.radioNowPlaying(path)
		radioArt := ""
		if radio {
			radioArt = m.artURL(artwork)
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		changed := path != m.last.Path
		becameActive := !changed && m.last.Status == "Stopped" && active
		v.Volume = m.last.Volume
		if !changed {
			v.Name, v.Artist, v.Album, v.ArtURL = m.last.Name, m.last.Artist, m.last.Album, m.last.ArtURL
		}
		if radio {
			mprisRadioMetadata(&v, station.Name, song)
			v.ArtURL = radioArt
		}
		m.last = v
		m.service.Update(v)
		m.mu.Unlock()
		if changed && path != "" && !radio {
			go m.enrich(path, s.ffmpegPath)
		}
		if path != "" && (changed && active || becameActive) {
			go m.readVolume(path)
		}
	})
}

func mprisMediaPath(s *FyneScreen) string {
	if path := s.nowPlayingPath(); path != "" {
		return path
	}
	if s.ExternalMediaURL != nil && s.ExternalMediaURL.Checked {
		if s.MediaText != nil {
			return strings.TrimSpace(s.MediaText.Text)
		}
		return ""
	}
	return s.mediafile
}

func bindingSeconds(value interface{ Get() (string, error) }) int64 {
	if value == nil {
		return 0
	}
	clock, err := value.Get()
	if err != nil {
		return 0
	}
	seconds, err := utils.ClockTimeToSeconds(clock)
	if err != nil || seconds < 0 {
		return 0
	}
	return int64(seconds)
}

func (m *guiMPRIS) enrich(path, ffmpegPath string) {
	v := mpris.Snapshot{Name: metadata.StripBidiControls(filepath.Base(path))}
	if !strings.Contains(path, "://") {
		if tag, err := tunetag.Open(path); err == nil {
			if title := strings.TrimSpace(metadata.StripBidiControls(tag.Title())); title != "" {
				v.Name = title
			}
			v.Artist = metadata.StripBidiControls(tag.Artist())
			v.Album = metadata.StripBidiControls(tag.Album())
		}
		var asset *metadata.ArtworkAsset
		if kind := mediamodel.KindForPath(path); kind == mediamodel.MediaKindAudio {
			_, asset = m.screen.resolveCachedGUIArtwork(path, "audio/mpeg", true)
		} else {
			asset, _ = mediaartwork.Resolve(m.ctx, mediaartwork.Request{Path: path, Kind: kind, FFmpegPath: ffmpegPath})
		}
		v.ArtURL = m.artURL(asset)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.last.Path != path {
		return
	}
	m.last.Name, m.last.Artist, m.last.Album, m.last.ArtURL = v.Name, v.Artist, v.Album, v.ArtURL
	m.service.Update(m.last)
}

// ICY titles are usually "Artist - Title"; the station becomes the album.
func mprisRadioMetadata(v *mpris.Snapshot, station, song string) {
	v.Name, v.Artist, v.Album = station, "", ""
	if song == "" {
		return
	}
	v.Name, v.Album = song, station
	if artist, title, found := strings.Cut(song, " - "); found && strings.TrimSpace(artist) != "" && strings.TrimSpace(title) != "" {
		v.Artist, v.Name = strings.TrimSpace(artist), strings.TrimSpace(title)
	}
}

func (m *guiMPRIS) artURL(asset *metadata.ArtworkAsset) string {
	if asset == nil {
		return ""
	}
	// Names are content hashes; radio refreshes reuse the written file.
	path := filepath.Join(m.dir, asset.ID+asset.Extension)
	if _, err := os.Stat(path); err != nil {
		if err := os.WriteFile(path, asset.Data, 0600); err != nil {
			return ""
		}
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func (m *guiMPRIS) seek(position int64) {
	if position < 0 {
		return
	}
	seekToPosition(m.screen, int(position/1_000_000))
}

func (m *guiMPRIS) seeked(position int64) {
	fyne.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed {
			return
		}
		if m.screen.CurrentPos != nil {
			_ = m.screen.CurrentPos.Set(utils.SecondsToClockTime(int(position / 1_000_000)))
		}
		m.last.PositionUS = position
		m.service.SetPositionUS(position, true)
	})
}

func (m *guiMPRIS) setVolume(value float64) {
	s := m.screen
	release, permitted := s.rendererPermit(false)
	if !permitted {
		return
	}
	defer release()
	value = min(max(value, 0), 1)
	client, tv := s.activeChromecastPlaybackClient(), s.tvdata
	switch {
	case s.activeAirPlayClient() != nil:
		if err := airplaySetVolume(s, int(math.Round(value*100))); err != nil {
			return
		}
	case client != nil:
		if err := client.SetVolume(float32(value)); err != nil {
			return
		}
	case tv != nil && tv.RenderingControlURL != "":
		if err := tv.SetVolumeSoapCall(strconv.Itoa(int(value * 100))); err != nil {
			return
		}
	default:
		return
	}
	m.volume(value)
}

// airplayKnownVolume is the level the AirPlay cast's client knows (set
// through it, or read by a volume step). It never asks the receiver for its
// level (GET_PARAMETER is unverified): this read runs unprompted on every cast.
func airplayKnownVolume(s *FyneScreen) (int, bool) {
	client := s.activeAirPlayClient()
	if client == nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), airplayPollTimeout)
	defer cancel()
	st, err := client.GetStatus(ctx)
	if err != nil || !st.VolumeKnown {
		return 0, false
	}
	return st.Volume, true
}

func (m *guiMPRIS) volume(value float64) {
	m.mu.Lock()
	if !m.closed {
		m.last.Volume = min(max(value, 0), 1)
	}
	m.mu.Unlock()
	m.refresh()
}

func (m *guiMPRIS) readVolume(path string) {
	s := m.screen
	var value float64
	client, tv := s.activeChromecastPlaybackClient(), s.tvdata
	switch {
	case s.activeAirPlayClient() != nil:
		level, ok := airplayKnownVolume(s)
		if !ok {
			return
		}
		value = float64(level) / 100
	case client != nil:
		status, err := client.GetStatus()
		if err != nil {
			return
		}
		value = float64(status.Volume)
	case tv != nil && tv.RenderingControlURL != "":
		level, err := tv.GetVolumeSoapCall()
		if err != nil {
			return
		}
		value = float64(level) / 100
	default:
		return
	}
	m.mu.Lock()
	if m.closed || m.last.Path != path {
		m.mu.Unlock()
		return
	}
	m.last.Volume = min(max(value, 0), 1)
	m.mu.Unlock()
	m.refresh()
}

var _ mprisBridge = (*guiMPRIS)(nil)
