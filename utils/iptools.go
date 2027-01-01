package utils

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// GetOutboundIP gets the preferred outbound IP of this machine
func GetOutboundIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)

	return localAddr.IP.String()
}

// URLtoListenIPandPort for a given internal URL,
// find the correct IP/Interface to listen to.
// The port may be taken before the caller binds it; ReserveListenAddress keeps it.
// A link-local IPv6 address keeps its zone, which listening needs; use
// ListenBaseURL for the URLs sent to a device.
func URLtoListenIPandPort(u string) (string, error) {
	ln, addr, err := listenForURL(u)
	if err != nil {
		return "", err
	}
	ln.Close()
	return addr, nil
}

// reservedListeners holds the listeners of ReserveListenAddress by address.
var reservedListeners = struct {
	sync.Mutex
	byAddr map[string]net.Listener
}{byAddr: make(map[string]net.Listener)}

// ReserveListenAddress is URLtoListenIPandPort holding the port until
// ListenReserved takes it over, so nothing else can bind it meanwhile. Call
// release once the server started or was given up; it never affects a listener
// that was taken over.
func ReserveListenAddress(u string) (addr string, release func(), err error) {
	ln, addr, err := listenForURL(u)
	if err != nil {
		return "", func() {}, err
	}
	reservedListeners.Lock()
	reservedListeners.byAddr[addr] = ln
	reservedListeners.Unlock()
	return addr, func() {
		reservedListeners.Lock()
		defer reservedListeners.Unlock()
		if reservedListeners.byAddr[addr] == ln {
			delete(reservedListeners.byAddr, addr)
			ln.Close()
		}
	}, nil
}

// ListenReserved returns the listener reserved for addr, or a new one.
func ListenReserved(addr string) (net.Listener, error) {
	reservedListeners.Lock()
	ln, ok := reservedListeners.byAddr[addr]
	delete(reservedListeners.byAddr, addr)
	reservedListeners.Unlock()
	if ok {
		return ln, nil
	}
	return net.Listen("tcp", addr)
}

func listenForURL(u string) (net.Listener, string, error) {
	parsedURL, err := url.Parse(u)
	if err != nil {
		return nil, "", fmt.Errorf("URLtoListenIPandPort parse error: %w", err)
	}

	callURL := parsedURL.Host
	if parsedURL.Port() == "" {
		switch parsedURL.Scheme {
		case "http":
			callURL = callURL + ":80"
		case "https":
			callURL = callURL + ":443"
		}
	}

	conn, err := net.Dial("udp", callURL)
	if err != nil {
		return nil, "", fmt.Errorf("URLtoListenIPandPort UDP call error: %w", err)
	}

	defer conn.Close()

	ipToListen, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return nil, "", fmt.Errorf("URLtoListenIPandPort local address error: %w", err)
	}
	ln, addr, err := listenFromPort(ipToListen, 3500)
	if err != nil {
		return nil, "", fmt.Errorf("URLtoListenIPandPort port error: %w", err)
	}

	return ln, addr, nil
}

// ListenBaseURL returns the http://host:port under which a device reaches
// listenAddr. An IPv6 zone names an interface of this machine, so it's left out.
func ListenBaseURL(listenAddr string) string {
	if addr, err := netip.ParseAddrPort(listenAddr); err == nil {
		listenAddr = netip.AddrPortFrom(addr.Addr().WithZone(""), addr.Port()).String()
	}
	return "http://" + listenAddr
}

// listenFromPort listens on the first free port of ip from port up.
func listenFromPort(ip string, port int) (net.Listener, string, error) {
	const maxAttempts = 1000
	for range maxAttempts {
		addr := net.JoinHostPort(ip, strconv.Itoa(port))
		ln, err := net.Listen("tcp", addr)
		switch {
		case err == nil:
			return ln, addr, nil
		case !isAddrInUse(err):
			return nil, "", fmt.Errorf("port pick error: %w", err)
		}
		port++
	}

	return nil, "", fmt.Errorf("port pick error. Exceeded maximum attempts")
}

// HostPortIsAlive - We use this function to periodically
// health check the selected device and decide if we want
// to keep the entry in the list or to remove it.
func HostPortIsAlive(h string) bool {
	conn, err := net.DialTimeout("tcp", h, time.Duration(2*time.Second))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
