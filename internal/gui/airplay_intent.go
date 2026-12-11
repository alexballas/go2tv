package gui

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
	return rt.startup != 0 || rt.loadAction != 0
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

// airplayBeginStartup marks a starting AirPlay cast: volume presses wait for
// its item instead of failing. Call end once the startup is over.
func airplayBeginStartup(screen *FyneScreen) (end func()) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	rt.startupSeq++
	token := rt.startupSeq
	rt.startup, rt.intent = token, airplayIntent{}
	rt.mu.Unlock()
	return func() {
		rt.mu.Lock()
		if rt.startup == token {
			rt.startup = 0
		}
		dropped := rt.settleIntentLocked()
		rt.mu.Unlock()
		if dropped {
			airplayShowMuted(screen, false)
		}
	}
}

// airplayEndLoad ends actionID's load when its item does not play.
func airplayEndLoad(screen *FyneScreen, actionID uint64) {
	rt := airplayRT(screen)
	rt.mu.Lock()
	if rt.loadAction == actionID {
		rt.loadAction = 0
	}
	dropped := rt.settleIntentLocked()
	rt.mu.Unlock()
	if dropped {
		airplayShowMuted(screen, false)
	}
}

// airplayTakeIntent ends the startup once actionID's item plays and returns
// the presses it must apply. Later presses reach the playing cast.
func airplayTakeIntent(screen *FyneScreen, actionID uint64) airplayIntent {
	rt := airplayRT(screen)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.loadAction != actionID {
		return airplayIntent{}
	}
	in := rt.intent
	rt.loadAction, rt.startup, rt.intent = 0, 0, airplayIntent{}
	return in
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
	var err error
	if in.delta != 0 {
		_, err = airplayAdjustVolume(screen, in.delta)
	}
	if err == nil && in.mute {
		if err = airplaySetMuted(screen, in.muted); err == nil {
			airplayShowMuted(screen, in.muted)
		}
	}
	if err != nil {
		// The status watcher shows the receiver's real mute state.
		screen.showPlaybackError(airplayUserError(err))
	}
}

// airplayCastStarting reports an AirPlay cast connecting or loading.
func (s *FyneScreen) airplayCastStarting() bool {
	rt := airplayRT(s)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.startingLocked()
}
