// Command delayproxy is a TCP proxy that adds a fixed network delay in front of a local node.
// It works on bytes, so HTTP and WebSocket are both delayed: half the RTT in each direction.
package main

import (
	"flag"
	"log"
	"net"
	"time"
)

type chunk struct {
	due time.Time
	b   []byte
}

func pipe(dst, src net.Conn, delay time.Duration) {
	ch := make(chan chunk, 4096)
	go func() {
		defer close(ch)
		for {
			b := make([]byte, 32*1024)
			n, err := src.Read(b)
			if n > 0 {
				ch <- chunk{time.Now().Add(delay), b[:n]}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range ch {
		if d := time.Until(c.due); d > 0 {
			time.Sleep(d)
		}
		if _, err := dst.Write(c.b); err != nil {
			break
		}
	}
	dst.Close()
	src.Close()
	for range ch { // let the reader finish
	}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8646", "address to listen on")
	target := flag.String("target", "127.0.0.1:8645", "node address")
	rtt := flag.Duration("rtt", 0, "round-trip time to add")
	flag.Parse()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%s -> %s, RTT +%s", *listen, *target, *rtt)
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			t, err := net.Dial("tcp", *target)
			if err != nil {
				c.Close()
				return
			}
			go pipe(t, c, *rtt/2)
			pipe(c, t, *rtt/2)
		}()
	}
}
