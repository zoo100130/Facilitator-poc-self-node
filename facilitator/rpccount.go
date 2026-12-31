package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"sync"
)

// countingTransport counts JSON-RPC calls by method, so we can report RPC calls per payment
// the same way an RPC provider would bill them (one HTTP JSON-RPC call = one request).
type countingTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	n    map[string]int64
	open int64 // HTTP requests waiting for a response
	peak int64
}

func newCountingTransport() *countingTransport {
	return &countingTransport{
		base: &http.Transport{MaxIdleConns: 4096, MaxIdleConnsPerHost: 4096, MaxConnsPerHost: 0},
		n:    map[string]int64{},
	}
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(b))
			c.record(b)
		}
	}
	c.mu.Lock()
	c.open++
	c.peak = max(c.peak, c.open)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.open--
		c.mu.Unlock()
	}()
	return c.base.RoundTrip(r)
}

func (c *countingTransport) record(b []byte) {
	type msg struct {
		Method string `json:"method"`
	}
	var one msg
	var many []msg
	c.mu.Lock()
	defer c.mu.Unlock()
	if json.Unmarshal(b, &one) == nil && one.Method != "" {
		c.n[one.Method]++
		return
	}
	if json.Unmarshal(b, &many) == nil {
		for _, m := range many {
			c.n[m.Method]++
		}
	}
}

func (c *countingTransport) add(method string, k int64) {
	c.mu.Lock()
	c.n[method] += k
	c.mu.Unlock()
}

func (c *countingTransport) reset() {
	c.mu.Lock()
	c.n = map[string]int64{}
	c.peak = c.open
	c.mu.Unlock()
}

func (c *countingTransport) peakOpen() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peak
}

type methodCount struct {
	Method string `json:"method"`
	Count  int64  `json:"count"`
}

func (c *countingTransport) snapshot() (total int64, list []methodCount) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for m, k := range c.n {
		total += k
		list = append(list, methodCount{m, k})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Count > list[j].Count })
	return
}
