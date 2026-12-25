package main

import (
	"net/http"
	"time"
)

func httpClient(t http.RoundTripper) *http.Client {
	return &http.Client{Transport: t, Timeout: 30 * time.Second}
}
