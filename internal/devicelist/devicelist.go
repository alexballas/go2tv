// Package devicelist prints one-shot device scans for scripts (go2tv -l -json).
package devicelist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"time"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/internal/airplaycreds"
)

// Entry is one device in the JSON list; url is what -t accepts. AirPlay
// entries add the receiver id and whether go2tv holds its pairing.
type Entry struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Type      string `json:"type"`
	AudioOnly bool   `json:"audio_only"`
	ID        string `json:"id,omitempty"`
	Paired    *bool  `json:"paired,omitempty"`
}

const (
	// scanRounds resends discovery once: a single lost multicast packet
	// would otherwise drop a device from a one-shot list.
	scanRounds  = 2
	dlnaDelay   = 2
	scanTimeout = 20 * time.Second
)

var (
	scan     = devices.ScanAllDevices
	hidden   = devices.HiddenSSDPLocations
	receiver = devices.AirPlayReceiver
	// openStore returns the AirPlay credential store; nil when unavailable.
	openStore = DefaultAirPlayStore
)

// DefaultAirPlayStore opens the pairing file the CLI, GUI and server mode
// share. It returns nil when the user config dir is unknown.
func DefaultAirPlayStore() airplaycreds.Store {
	path, err := airplaycreds.DefaultPath()
	if err != nil {
		return nil
	}
	return airplaycreds.NewFileStore(path)
}

// AirPlayPairing reports whether store holds credentials for the AirPlay
// device d, and whether casting to it needs `go2tv -pair` first (unpaired
// and not a PIN-less transient receiver). store may be nil.
func AirPlayPairing(store airplaycreds.Store, d devices.Device) (paired, needsPair bool) {
	paired, needsPair, _ = airPlayPairing(store, d)
	return paired, needsPair
}

// AirPlayNote is the -l hint after the AirPlay device d: the pairing command
// program (go2tv, go2tv-lite) needs run before a cast, else "".
func AirPlayNote(store airplaycreds.Store, d devices.Device, program string) string {
	_, needsPair, mode := airPlayPairing(store, d)
	if !needsPair {
		return ""
	}
	cmd := program + " -pair -t " + devices.AirPlayTargetURL(d.Addr)
	switch mode {
	case airplay.PairingPassword:
		return " (password required: " + cmd + ")"
	default:
		return " (not paired: " + cmd + ")"
	}
}

// airPlayPairing is AirPlayPairing plus the mode discovery announced.
func airPlayPairing(store airplaycreds.Store, d devices.Device) (paired, needsPair bool, mode airplay.PairingMode) {
	info, known := receiver(cmp.Or(d.ID, d.Addr))
	if known {
		mode = info.PairingMode()
	}
	id := cmp.Or(d.ID, info.PairingID)
	keys := []airplaycreds.Key{{ReceiverID: id, Addr: hostPort(d.Addr)}}
	if id != "" {
		// Receivers without psi announce their deviceid as pairing id.
		keys = append(keys, airplaycreds.Key{DeviceID: id})
	}
	if info.DeviceID != "" {
		// With the pairing id, so a record of an older pairing identity
		// (receiver reset, same MAC) is not taken for a valid pairing:
		// the cast would reject it too. The addr keeps receivers sharing
		// one host's MAC apart.
		keys = append(keys, airplaycreds.Key{ReceiverID: id, DeviceID: info.DeviceID, Addr: hostPort(d.Addr)})
	}
	if store != nil {
		for _, k := range keys {
			if _, ok, err := store.Lookup(k); err == nil && ok {
				return true, false, mode
			}
		}
	}
	return false, mode != airplay.PairingTransient, mode
}

// hostPort is the host:port of an http://host:port address, the form
// pairing records keep.
func hostPort(addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	return u.Host
}

// entry converts a discovered device; AirPlay gets its airplay:// target.
func entry(d devices.Device, store airplaycreds.Store) Entry {
	e := Entry{Name: d.Name, URL: d.Addr, Type: d.Type, AudioOnly: d.IsAudioOnly}
	if d.Type == devices.DeviceTypeAirPlay {
		paired, _ := AirPlayPairing(store, d)
		e.URL, e.ID, e.Paired = devices.AirPlayTargetURL(d.Addr), d.ID, &paired
	}
	return e
}

// WriteJSON runs scanRounds bounded discovery rounds back to back, merges them
// by URL and writes one JSON array to w. It returns the union of SSDP
// description URLs strict discovery hid across the rounds. No devices after a
// clean scan is [], not an error; cancellation, a deadline, or failure of every
// round with nothing found is an error.
func WriteJSON(ctx context.Context, w io.Writer) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	store := openStore()
	byURL := make(map[string]Entry)
	hiddenSet := make(map[string]struct{})
	var (
		scanErr error
		clean   bool
	)
	for range scanRounds {
		if ctx.Err() != nil {
			break
		}
		found, err := scan(ctx, dlnaDelay)
		switch {
		case err == nil, errors.Is(err, devices.ErrNoDeviceAvailable):
			clean = true
		default:
			scanErr = err
		}
		for _, loc := range hidden() {
			hiddenSet[loc] = struct{}{}
		}
		for _, d := range found {
			if _, ok := byURL[d.Addr]; !ok {
				byURL[d.Addr] = entry(d, store)
			}
		}
	}
	hiddenURLs := slices.Sorted(maps.Keys(hiddenSet))
	if len(byURL) == 0 {
		switch {
		case ctx.Err() != nil:
			return hiddenURLs, fmt.Errorf("WriteJSON: %w", ctx.Err())
		case !clean:
			return hiddenURLs, fmt.Errorf("WriteJSON: %w", scanErr)
		}
	}

	entries := slices.SortedFunc(maps.Values(byURL), func(a, b Entry) int {
		return cmp.Or(
			cmp.Compare(devices.TypeRank(a.Type), devices.TypeRank(b.Type)), cmp.Compare(a.Type, b.Type),
			cmp.Compare(a.Name, b.Name), cmp.Compare(a.URL, b.URL),
		)
	})
	if entries == nil {
		entries = []Entry{}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(entries); err != nil {
		return hiddenURLs, fmt.Errorf("WriteJSON: %w", err)
	}
	return hiddenURLs, nil
}

// WriteHiddenNotice tells the user, once, how many SSDP description URLs
// strict discovery ignored that relaxed discovery would fetch.
func WriteHiddenNotice(w io.Writer, hiddenURLs []string) {
	if n := len(hiddenURLs); n > 0 && !devices.RelaxedDiscovery() {
		fmt.Fprintf(w, "%d SSDP description URLs ignored by strict discovery; see -relaxed-discovery.\n", n)
	}
}
