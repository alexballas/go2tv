package gui

import (
	fyne "github.com/alexballas/refyne/v2"
	"go2tv.app/go2tv/v2/internal/airplaycast"
)

// airplayIntent holds volume presses made while an AirPlay cast connects or
// loads; the item applies them once it plays (airplayApplyIntent).
type airplayIntent struct {
	// delta is the summed volume steps.
	delta int
	// mute is set when muted holds a mute choice.
	mute, muted bool
}

// startingLocked reports a cast connecting or loading. The caller holds mu.
func (rt *airplayRuntime) startingLocked() bool {
	return rt.startupAction != 0 || rt.loadAction != 0
}

// settleIntentLocked drops the intent once no cast starts and reports a
// dropped mute, whose button must show unmuted again. The caller holds mu.
func (rt *airplayRuntime) settleIntentLocked() (droppedMute bool) {
	if rt.startingLocked() {
		return false
	}
	droppedMute = rt.intent.mute && rt.intent.muted
	rt.intent = airplayIntent{}
	return droppedMute
}

// airplayStartingEnded refreshes the UI once a startup ended without its
// item playing: mobile volume controls follow airplayCastStarting.
func airplayStartingEnded(screen *FyneScreen, droppedMute bool) {
	if droppedMute {
		airplayShowMuted(screen, false)
	}
	fyne.Do(screen.refreshPlaybackReadiness)
}

// airplayBeginStartup marks actionID's AirPlay cast as starting: volume
// presses wait for its item instead of failing, and mobile volume controls
// enable (airplayCastStarting). Call end once the startup is over.
func airplayBeginStartup(screen *FyneScreen, actionID uint64) (end func()) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	dropped := rt.intent.mute && rt.intent.muted
	rt.startupAction, rt.intent = actionID, airplayIntent{}
	rt.mu.Unlock()
	if dropped {
		airplayShowMuted(screen, false)
	}
	fyne.Do(screen.refreshPlaybackReadiness)
	return func() { airplayEndPhase(screen, &rt.startupAction, actionID) }
}

// airplayEndLoad ends actionID's load when its item does not play.
func airplayEndLoad(screen *FyneScreen, actionID uint64) {
	airplayEndPhase(screen, &airplayRT(screen).loadAction, actionID)
}

// airplayEndPhase clears phase (rt.startupAction or rt.loadAction) when
// actionID owns it, and refreshes the UI once no cast starts any more.
func airplayEndPhase(screen *FyneScreen, phase *uint64, actionID uint64) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	ended := *phase == actionID
	if ended {
		*phase = 0
	}
	dropped := rt.settleIntentLocked()
	ended = ended && !rt.startingLocked()
	rt.mu.Unlock()
	if ended || dropped {
		airplayStartingEnded(screen, dropped)
	}
}

// airplayBeginLoad marks actionID's item as loading on client. It returns
// false, marking nothing, for a replaced action: an older skip or restart
// must not take over a newer item's load or client.
func airplayBeginLoad(screen *FyneScreen, actionID uint64, client *airplaycast.Client) bool {
	// The action check takes screen.mu: never nest it inside rt.mu.
	current := screen.isChromecastActionCurrent(actionID)
	rt := airplayRT(screen)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	// Action IDs grow: a newer item began loading after the check above.
	if !current || actionID < rt.userAction {
		return false
	}
	rt.userClient, rt.userAction = client, actionID
	rt.loadAction = actionID
	return true
}

// airplayFinishStartup applies the presses held while actionID's item
// started, then ends the startup; later presses reach the playing cast.
// Presses made while it applies wait too and are applied next, in order. A
// replaced action applies nothing: a newer cast keeps its startup and
// presses. Call it off the UI thread.
func airplayFinishStartup(screen *FyneScreen, actionID uint64) {
	rt := airplayRT(screen)
	for {
		// The action check takes screen.mu: never nest it inside rt.mu.
		current := screen.isChromecastActionCurrent(actionID)
		rt.mu.Lock()
		// Action IDs grow: a newer startup or load began after the check
		// above.
		if !current || rt.startupAction > actionID || rt.loadAction > actionID {
			rt.mu.Unlock()
			airplayEndLoad(screen, actionID)
			return
		}
		in := rt.intent
		if in == (airplayIntent{}) {
			if rt.loadAction == actionID {
				rt.loadAction = 0
			}
			rt.startupAction = 0
			rt.mu.Unlock()
			return
		}
		rt.intent = airplayIntent{}
		rt.mu.Unlock()
		airplayApplyIntent(screen, in)
	}
}

// airplayDeferMute holds a mute press while a cast starts and shows it; it
// returns false, doing nothing, otherwise. Unmute takes a held mute back.
func airplayDeferMute(screen *FyneScreen, muted bool) bool {
	rt := airplayRT(screen)
	rt.mu.Lock()
	held := rt.startingLocked()
	switch {
	case !held:
	case !muted && rt.intent.mute && rt.intent.muted:
		rt.intent.mute = false
	default:
		rt.intent.mute, rt.intent.muted = true, muted
	}
	rt.mu.Unlock()
	if held {
		airplayShowMuted(screen, muted)
	}
	return held
}

// airplayDeferVolume holds a volume step while a cast starts; it returns
// false, doing nothing, otherwise. A level change unmutes, so it replaces a
// held mute.
func airplayDeferVolume(screen *FyneScreen, delta int) bool {
	rt := airplayRT(screen)
	rt.mu.Lock()
	held := rt.startingLocked()
	if held {
		rt.intent.delta = min(max(rt.intent.delta+delta, -100), 100)
		rt.intent.mute = false
	}
	rt.mu.Unlock()
	if held {
		airplayShowMuted(screen, false)
	}
	return held
}

// airplayApplyIntent applies presses held while the playing item started.
// Call it off the UI thread.
func airplayApplyIntent(screen *FyneScreen, in airplayIntent) {
	// On failure the status watcher shows the receiver's real mute state.
	if in.delta != 0 {
		if _, err := airplayAdjustVolume(screen, in.delta); err != nil {
			airplayControlFailed(screen, err, "could not send volume action")
			return
		}
	}
	if !in.mute {
		return
	}
	if err := airplaySetMuted(screen, in.muted); err != nil {
		airplayControlFailed(screen, err, "could not send mute action")
		return
	}
	airplayShowMuted(screen, in.muted)
}

// airplayCastStarting reports an AirPlay cast connecting or loading.
func (s *FyneScreen) airplayCastStarting() bool {
	rt := airplayRT(s)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.startingLocked()
}
