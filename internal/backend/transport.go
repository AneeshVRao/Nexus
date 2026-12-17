package backend

import (
	"net"
	"net/http"
	"time"
)

// TransportOptions configure the upstream HTTP transport.
type TransportOptions struct {
	// DialTimeout bounds TCP connection setup. Zero means no limit.
	DialTimeout time.Duration
	// ResponseHeaderTimeout bounds the wait for response headers after the
	// request is written, so a backend that accepts connections but never
	// answers cannot hold requests forever. Zero means no limit.
	ResponseHeaderTimeout time.Duration
	// MaxIdleConnsPerHost is the keep-alive pool size per backend. Zero uses
	// net/http's default of 2, which forces re-dialling under concurrency.
	MaxIdleConnsPerHost int
}

// NewTransport returns an upstream transport with the given limits.
func NewTransport(o TransportOptions) *http.Transport {
	return &http.Transport{
		Proxy: nil, // never route backend traffic through an environment proxy
		DialContext: (&net.Dialer{
			Timeout:   o.DialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          0, // no global cap; MaxIdleConnsPerHost bounds it
		MaxIdleConnsPerHost:   o.MaxIdleConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: o.ResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
