package airplaymedia

import (
	"crypto/rand"
	"fmt"
	"strings"

	"go2tv.app/go2tv/v2/httphandlers"
)

// routePrefix namespaces AirPlay routes; a random segment per item keeps a
// stale receiver request from reaching the next item.
const routePrefix = "/airplay/"

// Register mounts p on srv and returns the absolute URL to queue (the master
// playlist for HLS, the remote URL for FormDirectURL). base is the server
// URL the receiver reaches, e.g. "http://192.168.1.10:3500"; empty uses the
// server's listen address. srv must serve ServeMediaHandler on "/"
// (StartServing). Registering again moves p to the new route.
func (p *Prepared) Register(srv *httphandlers.HTTPserver, base string) (string, error) {
	if srv == nil {
		return "", fmt.Errorf("Prepared.Register: %w", ErrNoServer)
	}
	if p.Form == FormDirectURL {
		return p.URL, nil
	}
	if (p.Form == FormHLS || p.Form == FormLiveHLS) && p.Job == nil {
		return "", fmt.Errorf("Prepared.Register: no HLS job: %w", ErrNoMedia)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cleaned {
		return "", fmt.Errorf("Prepared.Register: %w", ErrCleanedUp)
	}
	unregister(p.srv, p.route, p.hls)
	p.srv, p.route = nil, ""

	base = serverBase(base, srv)
	prefix := routePrefix + strings.ToLower(rand.Text()) + "/"
	switch p.Form {
	case FormHLS, FormLiveHLS:
		srv.AddAirPlayHLS(prefix, p.Job.Dir())
		p.srv, p.route, p.hls = srv, prefix, true
		return base + prefix + p.Job.Master(), nil
	default:
		var media any = p.Path
		if p.open != nil {
			media = httphandlers.MediaReaderSeeker(p.open)
		}
		route := prefix + "media" + p.ext
		srv.AddAirPlayMedia(route, media, p.MediaType)
		p.srv, p.route, p.hls = srv, route, false
		return base + route, nil
	}
}

// Unregister removes p's route from srv (nil = the server it is registered
// on), cancelling in-flight requests. Safe to call when not registered.
func (p *Prepared) Unregister(srv *httphandlers.HTTPserver) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv == nil || (srv != nil && srv != p.srv) {
		return
	}
	unregister(p.srv, p.route, p.hls)
	p.srv, p.route = nil, ""
}

func unregister(srv *httphandlers.HTTPserver, route string, hls bool) {
	switch {
	case srv == nil || route == "":
	case hls:
		srv.RemoveAirPlayHLS(route)
	default:
		srv.RemoveAirPlayMedia(route)
	}
}

func serverBase(base string, srv *httphandlers.HTTPserver) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = srv.GetAddr()
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	return base
}
