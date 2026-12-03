package hub

import (
	"net"
	"sync"
	"testing"
	"time"
)

type chunk struct {
	b  []byte
	at time.Time
}

// latencyRelay listens on 127.0.0.1:0 and forwards each connection to target,
// delaying every byte by rtt/2 in each direction. Each direction is a delay
// line: a reader stamps chunks into a queue and a writer releases each one when
// due, so latency is added without capping bandwidth. Returns the relay's port.
func latencyRelay(t testing.TB, target string, rtt time.Duration) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	closed := false
	var wg sync.WaitGroup
	// track records c for cleanup; once cleanup began it closes c and reports false.
	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			c.Close()
			return false
		}
		conns = append(conns, c)
		return true
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				a.Close()
				continue
			}
			if !track(a) || !track(b) {
				a.Close()
				b.Close()
				return
			}
			wg.Add(2)
			go func() { defer wg.Done(); delayLine(a, b, rtt/2) }()
			go func() { defer wg.Done(); delayLine(b, a, rtt/2) }()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		closed = true
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return ln.Addr().(*net.TCPAddr).Port
}

// delayLine copies src to dst, each chunk held for d after it was read, then
// half-closes dst.
func delayLine(src, dst net.Conn, d time.Duration) {
	q := make(chan chunk, 1024) // 32 MiB of slack: far above any SSH window
	go func() {
		defer close(q)
		for {
			buf := make([]byte, 32<<10)
			n, err := src.Read(buf)
			if n > 0 {
				q <- chunk{buf[:n], time.Now()}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range q {
		if w := time.Until(c.at.Add(d)); w > 0 {
			time.Sleep(w)
		}
		if _, err := dst.Write(c.b); err != nil {
			dst.Close()
			src.Close()
			for range q { // drain so the reader never blocks
			}
			return
		}
	}
	if tc, ok := dst.(*net.TCPConn); ok {
		tc.CloseWrite()
	} else {
		dst.Close()
	}
}
