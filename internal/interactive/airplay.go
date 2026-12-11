package interactive

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/mattn/go-runewidth"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycli"
	"go2tv.app/go2tv/v2/utils"
)

const (
	// airplayVolumeStep is one Page Up/Down step, in percent.
	airplayVolumeStep = 5
	// airplayDefaultVolume is assumed when the receiver's level is unknown
	// and reading it fails.
	airplayDefaultVolume = 50
	// airplayControlTimeout bounds one key action.
	airplayControlTimeout = 15 * time.Second
	// airplayLoadWait bounds a key action while buffering: it can wait for
	// a restart's load (accept prompt, then a transcode starting).
	airplayLoadWait = airplay.DefaultAcceptTimeout + airplaycast.TranscodeStartTimeout + airplayControlTimeout

	volumeUnsupportedNote = "Volume not supported by this device"
)

// AirPlayScreen is the interactive CLI for AirPlay receivers. It implements
// airplaycli.UI.
type AirPlayScreen struct {
	Current     tcell.Screen
	exitCTXfunc context.CancelFunc

	ctx  context.Context
	sess *airplaycli.Session

	mu          sync.RWMutex
	lastAction  string
	last        airplaycast.Status
	volume      int
	volumeKnown bool
	volumeNo    bool
	skips       *skipper
	note        notice

	// drawMu orders drawing against Fini.
	drawMu  sync.Mutex
	closed  bool
	finOnce sync.Once
	exitErr error
	done    chan struct{}
}

// InitAirPlayScreen creates the AirPlay screen; ctxCancel (may be nil) is
// called when it exits.
func InitAirPlayScreen(ctxCancel context.CancelFunc) (*AirPlayScreen, error) {
	s, err := tcell.NewScreen()
	if err != nil {
		return nil, fmt.Errorf("airplay interactive: %w", err)
	}
	return newAirPlayScreen(s, ctxCancel), nil
}

func newAirPlayScreen(s tcell.Screen, ctxCancel context.CancelFunc) *AirPlayScreen {
	return &AirPlayScreen{Current: s, exitCTXfunc: ctxCancel, done: make(chan struct{})}
}

// Run shows playback until the media ends, ESC is pressed or ctx is done.
func (p *AirPlayScreen) Run(ctx context.Context, s *airplaycli.Session) error {
	p.ctx, p.sess = ctx, s
	scr := p.Current
	if err := scr.Init(); err != nil {
		return fmt.Errorf("airplay interactive: %w", err)
	}
	scr.SetStyle(tcell.StyleDefault.Background(tcell.ColorBlack).Foreground(tcell.ColorWhite))
	s.Notify(func(msg string) {
		p.note.set(msg)
		p.EmitMsg(p.getLastAction())
	})
	defer s.Notify(nil)
	p.EmitMsg("Waiting for status...")

	go p.poll(ctx)
	go func() {
		select {
		case <-ctx.Done():
			p.finish(nil)
		case <-p.done:
		}
	}()

	for {
		switch ev := scr.PollEvent().(type) {
		case nil: // screen finalized
			p.finish(nil)
			return p.exitErr
		case *tcell.EventResize:
			scr.Sync()
			p.EmitMsg(p.getLastAction())
		case *tcell.EventKey:
			p.HandleKeyEvent(ev)
		}
	}
}

func (p *AirPlayScreen) poll(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case <-t.C:
		}
		st, err := p.sess.Client.GetStatus(ctx)
		if ctx.Err() != nil {
			return
		}
		p.handleStatus(st, err)
	}
}

// handleStatus applies one status poll; an end of playback exits once.
func (p *AirPlayScreen) handleStatus(st airplaycast.Status, err error) {
	if ended, why := p.sess.Watch.Step(st, err); ended {
		p.EmitMsg("Stopped")
		p.finish(why)
		return
	}
	if err != nil {
		return
	}
	p.mu.Lock()
	p.last = st
	if st.VolumeKnown {
		p.volume, p.volumeKnown = st.Volume, true
	}
	p.mu.Unlock()
	p.EmitMsg(airplaycli.StateText(st))
}

// finish closes the screen once; why is what Run returns.
func (p *AirPlayScreen) finish(why error) {
	p.finOnce.Do(func() {
		p.drawMu.Lock()
		p.closed, p.exitErr = true, why
		p.Current.Fini()
		p.drawMu.Unlock()
		close(p.done)
		if p.exitCTXfunc != nil {
			p.exitCTXfunc()
		}
	})
}

// Fini stops drawing and exits.
func (p *AirPlayScreen) Fini() { p.finish(nil) }

func (p *AirPlayScreen) emitStr(x, y int, style tcell.Style, str string) {
	for _, c := range str {
		var comb []rune
		w := runewidth.RuneWidth(c)
		if w == 0 {
			comb = []rune{c}
			c = ' '
			w = 1
		}
		p.Current.SetContent(x, y, c, comb, style)
		x += w
	}
}

func (p *AirPlayScreen) emitCentered(y int, style tcell.Style, str string) {
	w, _ := p.Current.Size()
	p.emitStr(w/2-runewidth.StringWidth(str)/2, y, style, str)
}

// EmitMsg draws the screen with inputtext as the state line.
func (p *AirPlayScreen) EmitMsg(inputtext string) {
	p.updateLastAction(inputtext)
	p.mu.RLock()
	muted, volumeNo := p.last.Muted, p.volumeNo
	p.mu.RUnlock()
	var title, audio string
	if p.sess != nil {
		title, audio = p.sess.Title, p.sess.AudioLabel
	}

	p.drawMu.Lock()
	defer p.drawMu.Unlock()
	if p.closed {
		return
	}
	s := p.Current
	_, h := s.Size()
	boldStyle := tcell.StyleDefault.Background(tcell.ColorBlack).Foreground(tcell.ColorWhite).Bold(true)
	blinkStyle := tcell.StyleDefault.Background(tcell.ColorBlack).Foreground(tcell.ColorWhite).Blink(true)

	s.Clear()
	p.emitCentered(h/2-2, tcell.StyleDefault, "Title: "+title)
	if audio != "" {
		p.emitCentered(h/2-1, tcell.StyleDefault, "Audio: "+audio)
	}
	if note := p.note.get(); note != "" {
		p.emitCentered(h/2+1, tcell.StyleDefault, note)
	}
	switch inputtext {
	case "Waiting for status...", "Buffering...":
		p.emitCentered(h/2, blinkStyle, inputtext)
	default:
		p.emitCentered(h/2, boldStyle, inputtext)
	}
	p.emitStr(1, 1, tcell.StyleDefault, "Press ESC to stop and exit.")
	if muted {
		p.emitCentered(h/2+2, blinkStyle, "MUTED")
	}
	p.emitCentered(h/2+4, tcell.StyleDefault, `"p" (Play/Pause)`)
	if volumeNo {
		p.emitCentered(h/2+6, tcell.StyleDefault, volumeUnsupportedNote)
		p.emitCentered(h/2+8, tcell.StyleDefault, skipHelp)
	} else {
		p.emitCentered(h/2+6, tcell.StyleDefault, `"m" (Mute/Unmute)`)
		p.emitCentered(h/2+8, tcell.StyleDefault, `"Page Up" "Page Down" (Volume Up/Down)`)
		p.emitCentered(h/2+10, tcell.StyleDefault, skipHelp)
	}
	s.Show()
}

// HandleKeyEvent handles key presses. Receiver calls run off the event loop:
// they can wait on a restart that is loading.
func (p *AirPlayScreen) HandleKeyEvent(ev *tcell.EventKey) {
	if p.sess == nil || p.sess.Client == nil {
		return
	}
	switch ev.Key() {
	case tcell.KeyEscape, tcell.KeyCtrlC:
		_ = p.sess.Client.Close()
		p.finish(nil)
		return
	case tcell.KeyPgUp:
		go p.changeVolume(airplayVolumeStep)
		return
	case tcell.KeyPgDn:
		go p.changeVolume(-airplayVolumeStep)
		return
	}
	if delta, ok := skipDelta(ev.Key()); ok {
		p.queueSkip(delta)
		return
	}
	switch ev.Rune() {
	case 'p':
		go p.togglePause()
	case 'm':
		go p.toggleMute()
	}
}

func (p *AirPlayScreen) control() (context.Context, context.CancelFunc) {
	return context.WithTimeout(p.ctx, airplayControlTimeout)
}

// controlWhile is control for an action taken in state. While buffering the
// client can be busy loading a restart: note shows meanwhile and the action
// gets as long as a load.
func (p *AirPlayScreen) controlWhile(state, note string) (context.Context, context.CancelFunc) {
	if state != airplaycast.StateBuffering {
		return p.control()
	}
	p.note.set(note)
	p.EmitMsg(p.getLastAction())
	return context.WithTimeout(p.ctx, airplayLoadWait)
}

func (p *AirPlayScreen) togglePause() {
	p.mu.RLock()
	state := p.last.PlayerState
	p.mu.RUnlock()
	ctx, cancel := p.controlWhile(state, "Pausing after buffering…")
	defer cancel()
	switch state {
	case airplaycast.StatePlaying:
		if p.sess.Client.Pause(ctx) == nil {
			p.EmitMsg("Paused")
		}
	case airplaycast.StatePaused:
		if p.sess.Client.Play(ctx) == nil {
			p.EmitMsg("Playing")
		}
	case airplaycast.StateBuffering:
		// Waits for a restart that is loading, then pauses the new item.
		if err := p.sess.Client.Pause(ctx); err != nil {
			p.note.set("Pause unavailable while buffering")
			p.EmitMsg(p.getLastAction())
			return
		}
		p.note.set("Paused")
		p.EmitMsg("Paused")
	default:
		p.note.set("Nothing playing yet")
		p.EmitMsg(p.getLastAction())
	}
}

func (p *AirPlayScreen) changeVolume(delta int) {
	p.mu.RLock()
	level, known, unsupported, state := p.volume, p.volumeKnown, p.volumeNo, p.last.PlayerState
	p.mu.RUnlock()
	if unsupported {
		p.note.set(volumeUnsupportedNote)
		p.EmitMsg(p.getLastAction())
		return
	}
	ctx, cancel := p.controlWhile(state, "Changing volume after buffering…")
	defer cancel()
	if !known {
		// Step from the receiver's level: a guess can step the wrong way.
		level = airplayDefaultVolume
		if v, err := p.sess.Client.Volume(ctx); err == nil {
			level = v
		}
	}
	level = min(max(level+delta, 0), 100)
	err := p.sess.Client.SetVolume(ctx, level)
	if p.volumeResult(err) {
		p.mu.Lock()
		p.volume, p.volumeKnown, p.last.Muted = level, true, false
		p.mu.Unlock()
		p.note.set(fmt.Sprintf("Volume %d%%", level))
	}
	p.EmitMsg(p.getLastAction())
}

func (p *AirPlayScreen) toggleMute() {
	p.mu.RLock()
	muted, unsupported := p.last.Muted, p.volumeNo
	p.mu.RUnlock()
	if unsupported {
		p.note.set(volumeUnsupportedNote)
		p.EmitMsg(p.getLastAction())
		return
	}
	ctx, cancel := p.control()
	defer cancel()
	if p.volumeResult(p.sess.Client.SetMuted(ctx, !muted)) {
		p.mu.Lock()
		p.last.Muted = !muted
		p.mu.Unlock()
	}
	p.EmitMsg(p.getLastAction())
}

// volumeResult notes a failed volume call; a receiver without volume
// support hides the volume keys for good.
func (p *AirPlayScreen) volumeResult(err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, airplaycast.ErrVolumeUnsupported):
		p.mu.Lock()
		p.volumeNo = true
		p.mu.Unlock()
		p.note.set(volumeUnsupportedNote)
	default:
		p.note.set("Volume change failed")
	}
	return false
}

func (p *AirPlayScreen) queueSkip(delta int) {
	p.mu.Lock()
	if p.skips == nil {
		p.skips = &skipper{seek: p.skip}
	}
	skips := p.skips
	p.mu.Unlock()
	skips.add(delta)
	p.note.set(formatSkip(skips.pending()))
	p.EmitMsg(p.getLastAction())
}

func (p *AirPlayScreen) skip(delta int) {
	target, err := p.sess.Skip(p.ctx, delta)
	p.mu.RLock()
	buffering := p.last.PlayerState == airplaycast.StateBuffering
	p.mu.RUnlock()
	switch {
	case errors.Is(err, airplaycli.ErrLiveSeek):
		p.note.set("Seeking unavailable for live")
	case errors.Is(err, airplaycli.ErrRestartFailed):
		p.note.set("Seek failed")
	case err != nil && buffering:
		p.note.set("Seek unavailable while buffering, try again")
	case err != nil:
		p.note.set("Seek unavailable")
	default:
		p.note.set("Seeked to " + utils.SecondsToClockTime(target))
	}
	p.EmitMsg(p.getLastAction())
}

func (p *AirPlayScreen) getLastAction() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastAction
}

func (p *AirPlayScreen) updateLastAction(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAction = s
}
