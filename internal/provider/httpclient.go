package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// dnsServers are queried directly, bypassing the Docker embedded DNS
// (127.0.0.11). That resolver is unreliable in long-running containers: its
// connection can go stale after hours, causing "server misbehaving" errors.
var dnsServers = []string{
	"1.1.1.1:53",
	"8.8.8.8:53",
	"9.9.9.9:53",
}

// publicResolver resolves hostnames against the public DNS servers above over
// TCP, avoiding the Docker embedded resolver for external HTTP calls.
var publicResolver = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		var errs []error
		for _, addr := range dnsServers {
			conn, err := d.DialContext(ctx, network, addr)
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	},
}

// NewHTTPClient returns an http.Client that diales via publicResolver for
// hostname resolution (Bypassing Docker's 127.0.0.11) and reuses connections
// so DNS is resolved once per connection instead of once per request.
func NewHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Resolver:  publicResolver,
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       5 * time.Minute,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}

	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
	}
}
