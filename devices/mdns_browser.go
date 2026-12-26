package devices

import (
	"context"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/mdns"
)

const (
	// mDNS query timeout per request
	mdnsQueryTimeout = 750 * time.Millisecond
	// Faster polling while cache is empty for quick first discovery
	mdnsPollIntervalFast = time.Second
	// Slower polling once at least one device is known to reduce network load
	mdnsPollIntervalSlow = 4 * time.Second
	// Interface refresh cadence for add/remove changes
	mdnsIfaceRefreshInterval = 20 * time.Second
	// mdnsEntryBuffer holds one query's answers until it returns.
	mdnsEntryBuffer = 256
	// fallbackIface stands for the OS default interface (nil).
	fallbackIface = -1
)

// mdnsBrowser polls one DNS-SD service on every active IPv4 multicast
// interface (plus a fallback worker when none qualifies) and feeds answers to
// upsert. The hashicorp client emits any complete entry it hears, so upsert
// must filter by service itself.
type mdnsBrowser struct {
	// label names the protocol in logs.
	label   string
	service string
	upsert  func(iface int, entry *mdns.ServiceEntry)
	// fill completes an entry before upsert (optional).
	fill func(*net.Interface, *mdns.ServiceEntry)
	// finishRound runs after each completed query on iface (expiry
	// bookkeeping).
	finishRound func(iface int)
	// keepIfaces runs after each interface refresh with a test for the
	// interfaces still polled (optional).
	keepIfaces func(polled func(iface int) bool)
	// notify runs after each query attempt (RefreshDiscovery signal).
	notify func()
	// count is the cached device count; it picks the poll interval.
	count      func() int
	warmupOnce sync.Once
}

func (b *mdnsBrowser) params(entries chan<- *mdns.ServiceEntry, iface *net.Interface, timeout time.Duration) *mdns.QueryParam {
	params := mdns.DefaultParams(b.service)
	params.Entries = entries
	params.Timeout = timeout
	params.DisableIPv6 = true
	params.WantUnicastResponse = true
	params.Logger = log.New(io.Discard, "", 0)
	if iface != nil {
		params.Interface = iface
	}
	return params
}

// warmup runs one query round on every interface and waits for it.
func (b *mdnsBrowser) warmup(ctx context.Context, timeout time.Duration) {
	interfaces := getActiveNetworkInterfaces()

	// One channel per interface: fill resolves on the interface that answered.
	// As in startWorker, only completed queries count towards expiry.
	type result struct {
		entries   chan *mdns.ServiceEntry
		completed bool
	}
	queryIface := func(iface *net.Interface) result {
		r := result{entries: make(chan *mdns.ServiceEntry, mdnsEntryBuffer)}
		if ctx.Err() != nil {
			return r
		}
		params := b.params(r.entries, iface, timeout)
		withMulticastGuard(func() {
			r.completed = mdns.Query(params) == nil && linkUp(iface)
		})
		return r
	}

	targets := []*net.Interface{nil}
	if len(interfaces) > 0 {
		targets = targets[:0]
		for i := range interfaces {
			targets = append(targets, &interfaces[i])
		}
	}
	results := make([]result, len(targets))
	var wg sync.WaitGroup
	for i, iface := range targets {
		wg.Go(func() { results[i] = queryIface(iface) })
	}
	wg.Wait()
	var answers []mdnsAnswer
	for i, r := range results {
		answers = collectAnswers(answers, r.entries, targets[i])
	}
	b.add(answers)
	for i, r := range results {
		if r.completed {
			b.finishRound(ifaceIndex(targets[i]))
		}
	}
	b.notify()

	discoveryDebugf("%s warmup interfaces=%d timeout=%s devices=%d", b.label, len(interfaces), timeout, b.count())
}

func ifaceIndex(iface *net.Interface) int {
	if iface == nil {
		return fallbackIface
	}
	return iface.Index
}

// linkUp reports whether iface still has a link. Without one a query is sent
// into the void, so its silence means nothing.
func linkUp(iface *net.Interface) bool {
	if iface == nil {
		return true
	}
	current, err := net.InterfaceByIndex(iface.Index)
	return err != nil || current.Flags&net.FlagRunning != 0
}

// mdnsAnswer is an entry and the interface that heard it.
type mdnsAnswer struct {
	iface *net.Interface
	entry *mdns.ServiceEntry
}

// collectAnswers appends the entries of a finished query. The hashicorp
// client keeps writing to an entry after sending it while the query runs, so
// entries are read only once their query has returned.
func collectAnswers(dst []mdnsAnswer, entries <-chan *mdns.ServiceEntry, iface *net.Interface) []mdnsAnswer {
	for {
		select {
		case entry := <-entries:
			dst = append(dst, mdnsAnswer{iface: iface, entry: entry})
		default:
			return dst
		}
	}
}

// add fills the answers in parallel, as a fill may wait on a query, then
// upserts them.
func (b *mdnsBrowser) add(answers []mdnsAnswer) {
	if b.fill != nil {
		var wg sync.WaitGroup
		for _, a := range answers {
			wg.Go(func() { b.fill(a.iface, a.entry) })
		}
		wg.Wait()
	}
	for _, a := range answers {
		b.upsert(ifaceIndex(a.iface), a.entry)
	}
}

func (b *mdnsBrowser) pollInterval() time.Duration {
	if b.count() > 0 {
		return mdnsPollIntervalSlow
	}
	return mdnsPollIntervalFast
}

// startWorker polls on iface (nil: OS default) until the returned cancel.
func (b *mdnsBrowser) startWorker(parent context.Context, iface *net.Interface) context.CancelFunc {
	entriesCh := make(chan *mdns.ServiceEntry, mdnsEntryBuffer)
	workerCtx, cancel := context.WithCancel(parent)

	go func() {
		pollTimer := time.NewTimer(0)
		defer pollTimer.Stop()

		for {
			select {
			case <-workerCtx.Done():
				return
			case <-pollTimer.C:
			}

			params := b.params(entriesCh, iface, mdnsQueryTimeout)
			var queryErr error
			withMulticastGuard(func() {
				queryErr = mdns.Query(params)
			})
			b.add(collectAnswers(nil, entriesCh, iface))
			// A failing interface must not age the cache: only completed
			// queries count towards expiry.
			if queryErr == nil && linkUp(iface) {
				b.finishRound(ifaceIndex(iface))
			}
			b.notify()

			pollTimer.Reset(b.pollInterval())
		}
	}()

	return cancel
}

// run warms the cache once per process, then keeps one worker per active
// interface, re-checking interfaces every mdnsIfaceRefreshInterval, until ctx
// ends. Querying every interface handles hosts with several adapters (VPN,
// Hyper-V, Docker) where the OS default is not the one facing the devices.
func (b *mdnsBrowser) run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	pollWorkers := make(map[int]context.CancelFunc)
	refresh := func() {
		if b.keepIfaces != nil {
			defer func() {
				b.keepIfaces(func(iface int) bool { _, ok := pollWorkers[iface]; return ok })
			}()
		}
		interfaces := getActiveNetworkInterfaces()

		active := make(map[int]net.Interface, len(interfaces))
		for _, iface := range interfaces {
			active[iface.Index] = iface

			if _, ok := pollWorkers[iface.Index]; ok {
				continue
			}

			pollIface := iface
			pollWorkers[iface.Index] = b.startWorker(ctx, &pollIface)
			discoveryDebugf("%s discovery interface added name=%q index=%d", b.label, iface.Name, iface.Index)
		}

		for idx, cancel := range pollWorkers {
			if idx == fallbackIface {
				continue
			}
			if _, ok := active[idx]; !ok {
				discoveryDebugf("%s discovery interface removed index=%d", b.label, idx)
				cancel()
				delete(pollWorkers, idx)
			}
		}

		if len(interfaces) == 0 {
			if _, ok := pollWorkers[fallbackIface]; ok {
				return
			}
			pollWorkers[fallbackIface] = b.startWorker(ctx, nil)
			discoveryDebugf("%s discovery fallback worker enabled", b.label)
			return
		}
		if cancel, ok := pollWorkers[fallbackIface]; ok {
			discoveryDebugf("%s discovery fallback worker disabled", b.label)
			cancel()
			delete(pollWorkers, fallbackIface)
		}
	}

	b.warmupOnce.Do(func() {
		b.warmup(context.Background(), mdnsQueryTimeout)
	})

	refresh()

	refreshTicker := time.NewTicker(mdnsIfaceRefreshInterval)
	defer refreshTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			for _, cancel := range pollWorkers {
				cancel()
			}
			return
		case <-refreshTicker.C:
			refresh()
		}
	}
}

// getActiveNetworkInterfaces returns all network interfaces that are up,
// multicast-capable, not loopback, and have an IPv4 address: every interface
// mDNS devices might be reachable on.
func getActiveNetworkInterfaces() []net.Interface {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var active []net.Interface
	for _, iface := range interfaces {
		// Skip down, loopback, or non-multicast interfaces.
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagLoopback != 0 ||
			iface.Flags&net.FlagMulticast == 0 {
			continue
		}

		// Check if interface has an IPv4 address
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		hasIPv4 := false
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok {
				if ipnet.IP.To4() != nil && !ipnet.IP.IsLoopback() {
					hasIPv4 = true
					break
				}
			}
		}

		if hasIPv4 {
			active = append(active, iface)
		}
	}

	return active
}
