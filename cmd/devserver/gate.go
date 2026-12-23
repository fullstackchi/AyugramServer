package main

import (
	"io"
	"net"
	"sync"
)

// gate passes TCP connections on to an address, and can break them.
type gate struct {
	net.Listener
	target string

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]bool // from the callers
	left   int64             // bytes to the caller until everything breaks, or -1
}

func openGate(listen, target string) (*gate, error) {
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	g := &gate{Listener: l, target: target, conns: map[net.Conn]bool{}, left: -1}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go g.pass(c)
		}
	}()
	return g, nil
}

func (g *gate) pass(caller net.Conn) {
	defer caller.Close()
	if !g.enter(caller) {
		return
	}
	defer g.leave(caller)
	// A data centre of tgtest ends for ever if a connection closes before it
	// has sent these bytes.
	first := make([]byte, 4)
	if _, err := io.ReadFull(caller, first); err != nil {
		return
	}
	server, err := net.Dial("tcp", g.target)
	if err != nil {
		return
	}
	defer server.Close()
	if _, err := server.Write(first); err != nil {
		return
	}
	go func() {
		copyAll(server, caller, func(n int) int { return n })
		server.Close()
	}()
	copyAll(caller, server, g.take)
}

func (g *gate) enter(c net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.conns[c] = true
	return true
}

func (g *gate) leave(c net.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.conns, c)
}

// copyAll ends as soon as allowed permits fewer bytes than there are.
func copyAll(to, from net.Conn, allowed func(int) int) {
	b := make([]byte, 32<<10)
	for {
		n, err := from.Read(b)
		m := allowed(n)
		if _, failed := to.Write(b[:m]); failed != nil || err != nil || m < n {
			return
		}
	}
}

func (g *gate) take(n int) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.left < 0 {
		return n
	}
	if int64(n) <= g.left {
		g.left -= int64(n)
		return n
	}
	n, g.left = int(g.left), -1
	return n
}

// cut breaks the connection that receives the last of so many bytes.
func (g *gate) cut(bytes int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.left = bytes
}

// close breaks all connections and refuses new ones until it is opened again.
func (g *gate) close(closed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed = closed; closed {
		for c := range g.conns {
			c.Close()
		}
	}
}
