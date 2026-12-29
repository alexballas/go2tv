package soapcalls

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

const (
	soapHTTPClientTimeout         = 20 * time.Second
	soapHTTPDialTimeout           = 5 * time.Second
	soapHTTPKeepAlive             = 30 * time.Second
	soapHTTPTLSHandshakeTimeout   = 5 * time.Second
	soapHTTPResponseHeaderTimeout = 10 * time.Second
	soapHTTPExpectContinueTimeout = time.Second
	soapHTTPIdleConnTimeout       = 90 * time.Second
)

// PlayResponseTimeout bounds the Play reply. Some renderers (e.g. LG webOS)
// probe the media before answering Play, which can exceed the default
// header timeout for large 4K files.
const PlayResponseTimeout = 45 * time.Second

// playResponseTimeout is PlayResponseTimeout, shortened by tests.
var playResponseTimeout = PlayResponseTimeout

var soapHTTPTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   soapHTTPDialTimeout,
		KeepAlive: soapHTTPKeepAlive,
	}).DialContext,
	TLSHandshakeTimeout:   soapHTTPTLSHandshakeTimeout,
	ResponseHeaderTimeout: soapHTTPResponseHeaderTimeout,
	ExpectContinueTimeout: soapHTTPExpectContinueTimeout,
	IdleConnTimeout:       soapHTTPIdleConnTimeout,
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   soapHTTPClientTimeout,
		Transport: soapHTTPTransport,
	}
}

func (p *TVPayload) httpClient(endpoint *url.URL) *http.Client {
	if p != nil && endpoint != nil {
		if pinned, err := netip.ParseAddr(p.PinnedIP); err == nil {
			return rendererHTTPClient(endpoint, pinned)
		}
	}
	return newHTTPClient()
}

// withResponseTimeout returns c with its overall and response-header timeouts
// set to d. c must be freshly built; the shared transport is cloned, not mutated.
func withResponseTimeout(c *http.Client, d time.Duration) *http.Client {
	if t, ok := c.Transport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = d
		c.Transport = t
	}
	c.Timeout = d
	return c
}

func (p *TVPayload) retryableHTTPClient(endpoint *url.URL, retryMax int) *http.Client {
	retryClient := retryablehttp.NewClient()
	retryClient.RetryMax = retryMax
	retryClient.Logger = nil
	retryClient.HTTPClient = p.httpClient(endpoint)
	return retryClient.StandardClient()
}
