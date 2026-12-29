package soapcalls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go2tv.app/go2tv/v3/utils"
)

const (
	maxRendererRedirects       = 10
	maxRendererDescriptionBody = 2 << 20
	maxSOAPResponseBody        = 1 << 20
)

var errResponseTooLarge = errors.New("renderer response too large")

// validateRendererLocation returns the renderer URL and the address it's pinned
// to, which keeps the zone of a link-local IPv6 host (fe80::1%eth0).
func validateRendererLocation(ctx context.Context, raw string) (*url.URL, netip.Addr, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, netip.Addr{}, errors.New("renderer URL invalid")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, netip.Addr{}, errors.New("renderer URL scheme invalid")
	}
	if u.User != nil {
		return nil, netip.Addr{}, errors.New("renderer URL userinfo forbidden")
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil {
		return nil, netip.Addr{}, fmt.Errorf("resolve renderer: %w", err)
	}
	if len(addresses) == 0 {
		return nil, netip.Addr{}, errors.New("renderer did not resolve")
	}

	// The pinned address is what every later request dials, so a renderer cannot
	// answer discovery from one host and point control traffic at another. We do
	// not additionally require it to sit on one of our own subnets: renderers
	// reached through a router are legitimate, and Android blocks interface
	// enumeration outright, which made such a check reject every device.
	pinned, ok := netip.AddrFromSlice(addresses[0].IP)
	if !ok {
		return nil, netip.Addr{}, errors.New("renderer address invalid")
	}
	return u, pinned.Unmap().WithZone(addresses[0].Zone), nil
}

// PinnedListenAddress returns the local ip:port to serve media from for the
// renderer at pinnedIP (DMRextracted.PinnedIP). It never resolves a name: a
// second lookup could answer differently and serve from another interface than
// the one control traffic uses.
func PinnedListenAddress(pinnedIP string) (string, error) {
	addr, release, err := ReservePinnedListenAddress(pinnedIP)
	release()
	return addr, err
}

// ReservePinnedListenAddress is PinnedListenAddress holding the port, see
// utils.ReserveListenAddress.
func ReservePinnedListenAddress(pinnedIP string) (addr string, release func(), err error) {
	ip, err := netip.ParseAddr(pinnedIP)
	if err != nil {
		return "", func() {}, fmt.Errorf("PinnedListenAddress: %w", err)
	}
	// The port only completes the address; no packet is sent to it.
	target := url.URL{Scheme: "http", Host: netip.AddrPortFrom(ip, 80).String()}
	addr, release, err = utils.ReserveListenAddress(target.String())
	if err != nil {
		return "", release, fmt.Errorf("PinnedListenAddress: %w", err)
	}
	return addr, release, nil
}

func rendererHTTPClient(location *url.URL, pinned netip.Addr) *http.Client {
	base := soapHTTPTransport.Clone()
	base.Proxy = nil
	// Each call gets its own transport, so pooled conns are never reused; some
	// renderers (e.g. Chromecast) ignore Connection: close and would sit idle.
	base.DisableKeepAlives = true
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		port := location.Port()
		if port == "" {
			if location.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		return (&net.Dialer{Timeout: soapHTTPDialTimeout, KeepAlive: soapHTTPKeepAlive}).DialContext(ctx, network, net.JoinHostPort(pinned.String(), port))
	}
	return &http.Client{
		Timeout:   soapHTTPClientTimeout,
		Transport: base,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// A custom CheckRedirect drops Go's default hop limit, so restore it.
			if len(via) == 0 || len(via) >= maxRendererRedirects || !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

// validateServiceEndpoints requires every service endpoint to sit on pinned.
// With literalOnly (discovery, before the user selects anything), hostnames are
// never resolved, so an unsolicited description cannot trigger DNS lookups: an
// IP-literal endpoint must equal pinned, and a hostname endpoint is accepted
// unchecked because discovery never contacts endpoints. Selection re-runs
// DMRextractor, which resolves and checks every endpoint before any SOAP call.
// Zones are ignored: renderers don't know ours, and only pinned is dialed.
// The port is free: many renderers serve control on a different port than the
// description.
func validateServiceEndpoints(ctx context.Context, pinned netip.Addr, extracted *DMRextracted, literalOnly bool) error {
	values := []string{extracted.AvtransportControlURL, extracted.AvtransportEventSubURL, extracted.RenderingControlURL, extracted.ConnectionManagerURL}
	pinnedIP := net.IP(pinned.Unmap().AsSlice())
	for _, raw := range values {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
			return errors.New("service endpoint invalid")
		}
		var ips []net.IP
		switch {
		case literalOnly:
			// netip parses zoned IPv6 literals (fe80::1%eth0) that net.ParseIP
			// rejects; they are literals, not hostnames, so they must match too.
			addr, err := netip.ParseAddr(u.Hostname())
			if err != nil {
				continue
			}
			ips = []net.IP{net.IP(addr.WithZone("").Unmap().AsSlice())}
		default:
			ips, err = net.DefaultResolver.LookupIP(ctx, "ip", u.Hostname())
			if err != nil {
				return fmt.Errorf("resolve service endpoint: %w", err)
			}
		}
		if !slices.ContainsFunc(ips, pinnedIP.Equal) {
			return errors.New("service endpoint host differs from discovery host")
		}
		if port := u.Port(); port != "" {
			if _, err := strconv.Atoi(port); err != nil {
				return errors.New("service endpoint port invalid")
			}
		}
	}
	return nil
}

func readCapped(body io.Reader, limit int64) ([]byte, error) {
	reader := io.LimitReader(body, limit+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errResponseTooLarge
	}
	return data, nil
}
