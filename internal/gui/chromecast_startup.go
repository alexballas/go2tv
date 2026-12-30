package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/devices"
)

const (
	chromecastConnectAttempts = 2
	// chromecastDefaultPort is the port castprotocol uses when an address has none.
	chromecastDefaultPort = "8009"
)

// chromecastDeviceAddr is device's host:port as castprotocol.CastClient.Addr
// gives it, or "" for a device of another type.
func chromecastDeviceAddr(device devType) string {
	if device.deviceType != devices.DeviceTypeChromecast || device.addr == "" {
		return ""
	}
	u, err := url.Parse(device.addr)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), chromecastDefaultPort))
}

// chromecastClientOwnsDevice reports whether client talks to device. The port
// counts: a speaker and the groups it leads share a host.
func chromecastClientOwnsDevice(client *castprotocol.CastClient, device devType) bool {
	if client == nil {
		return false
	}
	addr := chromecastDeviceAddr(device)
	return addr != "" && strings.EqualFold(client.Addr(), addr)
}

// installedChromecastClient is the open or reusable connection, nil for none.
// It and the helpers below hold mu for the field only: a client's own methods
// can wait for the network.
func (screen *FyneScreen) installedChromecastClient() *castprotocol.CastClient {
	screen.mu.RLock()
	defer screen.mu.RUnlock()
	return screen.chromecastClient
}

// dropChromecastClient forgets client, for the caller to close. It reports false
// when another one is installed by now.
func (screen *FyneScreen) dropChromecastClient(client *castprotocol.CastClient) bool {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	if screen.chromecastClient != client {
		return false
	}
	screen.chromecastClient = nil
	return true
}

// takeIdleChromecastClient drops and returns a connection no cast uses, for the
// caller to close once another device is selected.
func (screen *FyneScreen) takeIdleChromecastClient() *castprotocol.CastClient {
	client := screen.installedChromecastClient()
	if client == nil || !client.IsConnected() {
		return nil
	}
	// Active device is set before loading; keep that connection during startup.
	if chromecastClientOwnsDevice(client, screen.getActiveDevice()) || !screen.dropChromecastClient(client) {
		return nil
	}
	return client
}

// Stop must retain session ownership while reconnect has closed the old client.
func (screen *FyneScreen) chromecastClientForStop() *castprotocol.CastClient {
	screen.mu.RLock()
	client, device := screen.chromecastClient, screen.activeDevice
	screen.mu.RUnlock()
	if !chromecastClientOwnsDevice(client, device) {
		return nil
	}
	return client
}

func (screen *FyneScreen) installChromecastClientForAction(actionID uint64, client *castprotocol.CastClient) bool {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	if screen.chromecastActionID != actionID {
		return false
	}
	screen.chromecastClient = client
	return true
}

// chromecastRadioReplaceable reports whether a station switch can LOAD over
// the playing session instead of relaunching the receiver, as server mode does.
func (screen *FyneScreen) chromecastRadioReplaceable() bool {
	if done := screen.cancelPlaybackStartup(); done != nil {
		<-done
	}
	if screen.getScreenState() != "Playing" {
		return false
	}
	return chromecastClientOwnsDevice(screen.chromecastSessionClient(), screen.selectedDevice)
}

// releaseChromecastServer frees the media server of a Chromecast session that
// has ended, so the next cast can bind its port. The client stays for reuse.
func (screen *FyneScreen) releaseChromecastServer() {
	if server := screen.httpserver; server != nil {
		screen.httpserver = nil
		go server.StopServer()
	}
	if screen.cancelServerStop != nil {
		screen.cancelServerStop()
		screen.cancelServerStop = nil
	}
	screen.serverStopCTX = nil
}

// endReplacedChromecastSession stops a station the failed switch was meant to
// replace, so it does not keep playing behind a stopped UI.
func (screen *FyneScreen) endReplacedChromecastSession(device devType) {
	client := screen.installedChromecastClient()
	if !chromecastClientOwnsDevice(client, device) || !screen.dropChromecastClient(client) {
		return
	}
	if client.IsConnected() {
		_ = client.Stop()
	}
	_ = client.Close(false)
	if server := screen.httpserver; server != nil {
		screen.httpserver = nil
		server.StopServer()
	}
	if screen.cancelServerStop != nil {
		screen.cancelServerStop()
		screen.cancelServerStop = nil
	}
}

func connectChromecastForAction(screen *FyneScreen, actionID uint64, device devType) (*castprotocol.CastClient, error) {
	ctx := screen.playbackStartupContext()
	var lastErr error
	for attempt := range chromecastConnectAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !screen.isChromecastActionCurrent(actionID) {
			return nil, context.Canceled
		}
		client, err := castprotocol.NewCastClient(device.addr)
		if err != nil {
			return nil, fmt.Errorf("chromecast init: %w", err)
		}
		client.LogOutput = screen.Debug
		if err := client.ConnectContext(ctx); err == nil {
			if !screen.isChromecastActionCurrent(actionID) {
				_ = client.Close(false)
				return nil, context.Canceled
			}
			return client, nil
		} else {
			lastErr = err
		}
		_ = client.ForceClose()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt+1 < chromecastConnectAttempts {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, fmt.Errorf("chromecast connect: %w", lastErr)
}

func recoverableChromecastLoadError(err error) bool {
	if errors.Is(err, castprotocol.ErrCastDisconnected) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Socket reads/writes also fail with non-timeout errors such as connection
	// reset and broken pipe. Match the operation across platforms rather than
	// relying on platform-specific errno values.
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "read" || opErr.Op == "write") {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func retryChromecastStartupLoad(load func() error, actionCurrent func() bool, reconnectAndLoad func() error) error {
	err := load()
	if !recoverableChromecastLoadError(err) || !actionCurrent() {
		return err
	}
	return reconnectAndLoad()
}

func loadChromecastForAction(screen *FyneScreen, actionID uint64, device devType, client *castprotocol.CastClient, req castprotocol.LoadRequest) (*castprotocol.CastClient, error) {
	return loadChromecastForActionWith(screen, actionID, client, req,
		func() (*castprotocol.CastClient, error) {
			return connectChromecastForAction(screen, actionID, device)
		},
		func(client *castprotocol.CastClient, req castprotocol.LoadRequest) error {
			return client.LoadMediaContext(screen.playbackStartupContext(), req)
		},
	)
}

func loadChromecastForActionWith(
	screen *FyneScreen,
	actionID uint64,
	client *castprotocol.CastClient,
	req castprotocol.LoadRequest,
	connect func() (*castprotocol.CastClient, error),
	load func(*castprotocol.CastClient, castprotocol.LoadRequest) error,
) (*castprotocol.CastClient, error) {
	current := func() bool { return screen.isChromecastActionCurrent(actionID) }
	if !current() {
		return client, context.Canceled
	}
	loadCurrent := func(client *castprotocol.CastClient) error {
		ctx := screen.playbackStartupContext()
		if err := ctx.Err(); err != nil {
			return err
		}
		closed := make(chan struct{})
		cancelLoad := context.AfterFunc(ctx, func() {
			defer close(closed)
			client.StopAndClose(50 * time.Millisecond)
		})
		err := load(client, req)
		if !cancelLoad() {
			<-closed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	err := retryChromecastStartupLoad(
		func() error { return loadCurrent(client) },
		current,
		func() error {
			client.Log().Warn("cast connection lost during load; reconnecting", "Method", "LoadMedia")
			if client.IsConnected() && current() {
				_ = client.ForceClose()
			}
			replacement, err := connect()
			if err != nil {
				return fmt.Errorf("chromecast reconnect: %w", err)
			}
			if !screen.installChromecastClientForAction(actionID, replacement) {
				_ = replacement.Close(false)
				return context.Canceled
			}
			client = replacement
			return loadCurrent(client)
		},
	)
	return client, err
}
