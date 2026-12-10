package interactive

import (
	"strconv"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"

	"go2tv.app/go2tv/v2/internal/airplaycast"
	"go2tv.app/go2tv/v2/internal/airplaycli"
)

func TestAirPlayScreenEndDetection(t *testing.T) {
	// Steps: "STATE:item" receiver statuses ("IDLE" means FINISHED),
	// "restart" (a skip reload begins), "loaded:item" (it queued item).
	tt := []struct {
		name     string
		steps    []string
		wantFini int
	}{
		{name: "finished on current item exits once", steps: []string{"PLAYING:1", "IDLE:1", "IDLE:1"}, wantFini: 1},
		{name: "idle while restart loads is ignored", steps: []string{"PLAYING:1", "restart", "IDLE:1", "BUFFERING:2"}, wantFini: 0},
		{name: "stale item idle after restart is ignored", steps: []string{"PLAYING:1", "restart", "loaded:2", "IDLE:1", "PLAYING:2"}, wantFini: 0},
		{name: "restarted item finishing exits", steps: []string{"PLAYING:1", "restart", "loaded:2", "IDLE:1", "PLAYING:2", "IDLE:2"}, wantFini: 1},
		{name: "failed restart keeps watching the old item", steps: []string{"PLAYING:1", "restart", "loaded:0", "IDLE:1"}, wantFini: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			scr := tcell.NewSimulationScreen("UTF-8")
			if err := scr.Init(); err != nil {
				t.Fatalf("Init: %v", err)
			}
			fini := 0
			p := newAirPlayScreen(scr, func() { fini++ })
			p.sess = &airplaycli.Session{}
			p.sess.Watch.LoadDone(1)
			for _, step := range tc.steps {
				kind, arg, _ := strings.Cut(step, ":")
				item, _ := strconv.ParseUint(arg, 10, 64)
				switch kind {
				case "restart":
					p.sess.Watch.BeginLoad()
				case "loaded":
					p.sess.Watch.LoadDone(item)
				default:
					st := airplaycast.Status{PlayerState: kind, ItemID: item}
					if kind == airplaycast.StateIdle {
						st.IdleReason = airplaycast.IdleFinished
					}
					p.handleStatus(st, nil)
				}
			}
			if fini != tc.wantFini {
				t.Fatalf("screen exited %d times, want %d", fini, tc.wantFini)
			}
		})
	}
}
