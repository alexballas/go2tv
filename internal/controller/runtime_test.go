package controller

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"go2tv.app/go2tv/v2/internal/airplaycreds"
	"go2tv.app/go2tv/v2/internal/playback"
	"go2tv.app/go2tv/v2/internal/playbackadapter"
)

type stubDiscovery struct{}

func (stubDiscovery) Start(context.Context)         {}
func (stubDiscovery) Refresh(context.Context) error { return nil }
func (stubDiscovery) Snapshot() []playback.Device   { return nil }
func (stubDiscovery) Subscribe(int) (<-chan []playback.Device, func()) {
	ch := make(chan []playback.Device)
	return ch, func() { close(ch) }
}

func TestNewRuntimeConfigDiscoveryInjection(t *testing.T) {
	t.Parallel()
	injected := stubDiscovery{}
	cfg := NewRuntimeConfig(RuntimeConfig{Discovery: injected})
	if cfg.Discovery != injected {
		t.Fatalf("injected discovery not used: %T", cfg.Discovery)
	}

	// Nil keeps the standalone scanner-backed construction.
	cfg = NewRuntimeConfig(RuntimeConfig{})
	if _, ok := cfg.Discovery.(*playback.DiscoveryService); !ok {
		t.Fatalf("default discovery = %T, want *playback.DiscoveryService", cfg.Discovery)
	}
}

// Pairings saved by the GUI or CLI must reach server-mode AirPlay, and the
// receiver's accept prompt must be surfaced to the user.
func TestNewRuntimeConfigAirPlayWiring(t *testing.T) {
	t.Parallel()
	store := airplaycreds.NewFileStore(filepath.Join(t.TempDir(), "pairings.json"))
	log := &controllerEventLogger{}
	cfg := NewRuntimeConfig(RuntimeConfig{Discovery: stubDiscovery{}, AirPlayStore: store, Logger: log})
	factory, ok := cfg.TransportFactory.(*playbackadapter.Factory)
	if !ok {
		t.Fatalf("transport factory = %T", cfg.TransportFactory)
	}
	if factory.AirPlayStore != store {
		t.Fatalf("factory AirPlay store = %v, want runtime store", factory.AirPlayStore)
	}
	if factory.AirPlayAcceptPrompt == nil {
		t.Fatal("accept prompt not surfaced")
	}
	factory.AirPlayAcceptPrompt(playback.Device{Name: "Living Room Mac", Protocol: "AirPlay"})
	if got := log.snapshot(); !slices.Equal(got, []string{"Accept the AirPlay request on Living Room Mac"}) {
		t.Fatalf("logged = %q", got)
	}
}
