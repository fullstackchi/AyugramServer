package httpapi

import (
	"maps"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	maxConns       = 512
	maxConnsPerIP  = 128
	maxOpenPerUser = 32 // open requests per device, from the protocol

	// A stranger is a connection that has not yet shown a valid token. Strangers
	// may not take the places of the owner. An address from which a valid token
	// came within knownTime is not limited in this way.
	maxStrangers      = 256
	maxStrangersPerIP = 8
	strangerTime      = 10 * time.Second // for the handshake and the first request
	knownTime         = 30 * 24 * time.Hour
)

// limitListener closes new connections above the limits at once, before the
// expensive TLS handshake.
type limitListener struct {
	net.Listener
	mu    sync.Mutex
	total count
	perIP map[netip.Prefix]count
	known map[netip.Prefix]time.Time // the last valid token; they are also in the database
}

type count struct{ all, strangers int }

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		c := &limitConn{Conn: conn, l: l, ip: network(conn.RemoteAddr())}
		if !l.enter(c) {
			conn.Close()
			continue
		}
		return c, nil
	}
}

func (l *limitListener) enter(c *limitConn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.perIP[c.ip]
	c.stranger = time.Since(l.known[c.ip]) > knownTime
	if l.total.all >= maxConns || n.all >= maxConnsPerIP ||
		c.stranger && (l.total.strangers >= maxStrangers || n.strangers >= maxStrangersPerIP) {
		return false
	}
	l.add(c, 1)
	c.limit = time.AfterFunc(strangerTime, func() { c.Close() })
	return true
}

// add counts a connection, or with -1 its end.
func (l *limitListener) add(c *limitConn, by int) {
	n := l.perIP[c.ip]
	n.all += by
	l.total.all += by
	if c.stranger {
		n.strangers += by
		l.total.strangers += by
	}
	l.perIP[c.ip] = n
	if n.all == 0 {
		delete(l.perIP, c.ip)
	}
}

// network counts a whole IPv6 /64 as one address, because one customer usually
// owns all of it.
func network(a net.Addr) netip.Prefix {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Prefix{}
	}
	ip, bits := ap.Addr().Unmap().WithZone(""), 64
	if ip.Is4() {
		bits = 32
	}
	p, _ := ip.Prefix(bits)
	return p
}

type limitConn struct {
	net.Conn
	l     *limitListener
	ip    netip.Prefix
	limit *time.Timer // set under l.mu, because its function reads it
	once  sync.Once

	stranger bool // protected by l.mu
}

// trust is called after a valid token. It reports whether the address should be
// stored, which is once a day.
func (c *limitConn) trust() bool {
	c.limit.Stop()
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	before, ok := c.l.known[c.ip]
	if !ok { // a new address is rare
		maps.DeleteFunc(c.l.known, func(_ netip.Prefix, at time.Time) bool { return time.Since(at) > knownTime })
	}
	now := time.Now()
	c.l.known[c.ip] = now
	if c.stranger {
		c.l.add(c, -1)
		c.stranger = false
		c.l.add(c, 1)
	}
	return now.Unix()/86400 != before.Unix()/86400
}

func (c *limitConn) Close() error {
	c.once.Do(func() {
		c.l.mu.Lock()
		defer c.l.mu.Unlock()
		c.limit.Stop()
		c.l.add(c, -1)
	})
	return c.Conn.Close()
}

// devices knows the open connections and requests of each device.
type devices struct {
	mu    sync.Mutex
	conns map[net.Conn]int64 // the device that last used the connection
	open  map[int64]int
}

// begin reports false if the device has too many open requests.
func (d *devices) begin(c net.Conn, device int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.open[device] >= maxOpenPerUser {
		return false
	}
	d.open[device]++
	d.conns[c] = device
	return true
}

func (d *devices) end(device int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.open[device]--; d.open[device] == 0 {
		delete(d.open, device)
	}
}

func (d *devices) forget(c net.Conn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.conns, c)
}

// closeExcept closes the connections of all devices that are not in valid.
func (d *devices) closeExcept(valid map[int64]bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for c, device := range d.conns {
		if !valid[device] {
			c.Close()
			delete(d.conns, c)
		}
	}
}
