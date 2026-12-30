package main

import (
	"net/http"
	"time"
)

const httpTimeout = 30 * time.Second

func httpClient(t http.RoundTripper) *http.Client {
	return &http.Client{Transport: t, Timeout: httpTimeout}
}
