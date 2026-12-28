package webui

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// Each client address may fail this often in a row and then regains one attempt
// per interval. Successful sign-ins cost nothing.
const (
	loginBurst       = 10
	loginRefill      = 6 * time.Second
	maxLoginClients  = 4096
	overflowClientID = "overflow"
)

type bucket struct {
	tokens float64
	seen   time.Time
}

// loginLimiter slows down guessing of the key. It is per process.
type loginLimiter struct {
	mu      sync.Mutex
	clients map[string]*bucket
	now     func() time.Time
}

func newLoginLimiter(now func() time.Time) *loginLimiter {
	return &loginLimiter{clients: make(map[string]*bucket), now: now}
}

// clientAddress is the address whose failed sign-ins are counted. It is the
// peer of the connection, unless that is a trusted proxy. Then X-Forwarded-For
// is read from the right, where each proxy adds the address it was called
// from, up to the first address which is not a trusted proxy. Whatever stands
// further left is the word of that address and is ignored.
func (h *Handler) clientAddress(r *http.Request) string {
	peer, ok := parseAddress(r.RemoteAddr)
	if !ok || !h.trusted(peer) {
		return r.RemoteAddr
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, ok := parseAddress(strings.TrimSpace(hops[i]))
		if !ok {
			break
		}
		if peer = hop; !h.trusted(hop) {
			break
		}
	}
	return peer.String()
}

func (h *Handler) trusted(addr netip.Addr) bool {
	return slices.ContainsFunc(h.proxies, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// parseAddress reads an address with or without a port, IPv4 in its own form.
func parseAddress(value string) (netip.Addr, bool) {
	if withPort, err := netip.ParseAddrPort(value); err == nil {
		return withPort.Addr().Unmap().WithZone(""), true
	}
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"))
	return addr.Unmap().WithZone(""), err == nil
}

// clientID groups an IPv6 /64, which one client usually owns as a whole.
func clientID(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if addr = addr.Unmap(); addr.Is6() {
		if prefix, err := addr.WithZone("").Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

func (l *loginLimiter) refilled(b *bucket, now time.Time) float64 {
	return min(loginBurst, b.tokens+float64(now.Sub(b.seen))/float64(loginRefill))
}

// take reserves one attempt before the key is compared, so that parallel
// requests cannot all pass. A refused attempt returns the wait until the next.
func (l *loginLimiter) take(client string) (ok bool, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.clients[client]
	if b == nil {
		if len(l.clients) >= maxLoginClients {
			for id, other := range l.clients {
				if l.refilled(other, now) >= loginBurst {
					delete(l.clients, id)
				}
			}
		}
		if len(l.clients) >= maxLoginClients {
			client = overflowClientID
			b = l.clients[client]
		}
		if b == nil {
			b = &bucket{tokens: loginBurst, seen: now}
			l.clients[client] = b
		}
	}
	b.tokens, b.seen = l.refilled(b, now), now
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) * float64(loginRefill))
	}
	b.tokens--
	return true, 0
}

// refund returns the attempt of a correct key.
func (l *loginLimiter) refund(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.clients[client]
	if b == nil {
		b = l.clients[overflowClientID]
	}
	if b != nil {
		b.tokens = min(loginBurst, b.tokens+1)
	}
}
