package interactive

import (
	"strconv"
	"sync"
	"time"

	"github.com/gdamore/tcell/v2"

	"go2tv.app/go2tv/v2/internal/playback"
	"go2tv.app/go2tv/v2/utils"
)

// skipSettle groups rapid key presses into one seek, so a transcoded stream
// restarts once instead of once per press.
const skipSettle = 400 * time.Millisecond

const skipHelp = `"←" "→" (Back 10s / Forward 30s)`

// skipper accumulates relative skips and runs them one at a time. Presses
// during a running seek (a restart can take seconds) become one seek after it.
type skipper struct {
	mu      sync.Mutex
	running bool
	delta   int
	timer   *time.Timer
	gen     uint64 // of timer; a fire of an older one is stale
	seek    func(delta int)
}

func (s *skipper) add(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delta += delta
	if s.timer != nil && s.timer.Stop() {
		s.timer.Reset(skipSettle)
		return
	}
	// No timer, or it already fired: arm a new one so the fire running
	// now sees it is stale.
	s.gen++
	gen := s.gen
	s.timer = time.AfterFunc(skipSettle, func() { s.fire(gen) })
}

func (s *skipper) pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delta
}

func (s *skipper) fire(gen uint64) {
	s.mu.Lock()
	if gen != s.gen {
		s.mu.Unlock() // a later press armed a newer timer
		return
	}
	s.timer = nil
	s.mu.Unlock()
	s.drain()
}

// drain runs the settled skips; a running seek drains what arrives during it.
func (s *skipper) drain() {
	for {
		s.mu.Lock()
		if s.running || s.delta == 0 || s.timer != nil {
			s.mu.Unlock()
			return
		}
		delta := s.delta
		s.delta, s.running = 0, true
		s.mu.Unlock()

		s.seek(delta)

		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}
}

// skipDelta maps arrow keys to the shared skip steps.
func skipDelta(key tcell.Key) (int, bool) {
	switch key {
	case tcell.KeyLeft:
		return -playback.SkipBackSeconds, true
	case tcell.KeyRight:
		return playback.SkipForwardSeconds, true
	}
	return 0, false
}

func formatSkip(delta int) string {
	if delta > 0 {
		return "Skip +" + strconv.Itoa(delta) + "s"
	}
	return "Skip " + strconv.Itoa(delta) + "s"
}

// skipNote is the notice after a skip to target.
func skipNote(target int, err error) string {
	if err != nil {
		return "Seek unavailable"
	}
	return "Seeked to " + utils.SecondsToClockTime(target)
}

// notice is a short-lived status line, e.g. a skip result.
type notice struct {
	mu    sync.Mutex
	text  string
	until time.Time
}

func (n *notice) set(text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.text, n.until = text, time.Now().Add(3*time.Second)
}

func (n *notice) get() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if time.Now().After(n.until) {
		return ""
	}
	return n.text
}
