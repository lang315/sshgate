package hub

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestLatencyRelayAddsLatencyNotACap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 1)
				if _, err := io.ReadFull(c, buf); err != nil { // echo one byte
					return
				}
				c.Write(buf)
				io.Copy(io.Discard, c) // then swallow the bulk push
				c.Write([]byte{1})
			}()
		}
	}()
	const rtt = 100 * time.Millisecond
	port := latencyRelay(t, ln.Addr().String(), rtt)
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// (a) one round trip is about the RTT.
	start := time.Now()
	c.Write([]byte{7})
	io.ReadFull(c, make([]byte, 1))
	if d := time.Since(start); d < 90*time.Millisecond || d > 400*time.Millisecond {
		t.Fatalf("round trip %v, want about %v", d, rtt)
	}

	// (b) 8 MiB one way: serial 32 KiB chunks at 50 ms each would take 12.8 s.
	start = time.Now()
	buf := make([]byte, 32<<10)
	for i := 0; i < 256; i++ {
		if _, err := c.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
	c.(*net.TCPConn).CloseWrite()
	io.ReadFull(c, make([]byte, 1))
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("8 MiB took %v: relay looks bandwidth-capped", d)
	}
}
