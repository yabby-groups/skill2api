package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

type remoteFile struct {
	URL  string `json:"url"`
	Name string `json:"name"`
}

func validFetchURL(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == "" && !strings.Contains(u.Host, "%")
}
func origin(u *url.URL) string { return u.Scheme + "://" + strings.ToLower(u.Host) }
func validFiles(files []remoteFile) bool {
	for _, file := range files {
		u, err := url.Parse(file.URL)
		if err != nil || !validFetchURL(u) || !publicPath(file.Name) || path.Base(file.Name) != file.Name {
			return false
		}
	}
	return true
}

var deniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
}

func canDial(ip netip.Addr, internal bool) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	for _, block := range deniedNetworks {
		if block.Contains(ip) {
			return false
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() {
		return internal
	}
	return ip.IsGlobalUnicast()
}

var errFetch = errors.New("remote file unavailable")

// Resolve each hop once, validate the addresses and dial the selected literal.
// The original request hostname remains in Host and TLS verification.
func (s *service) download(ctx context.Context, v taskStatus, file remoteFile) error {
	u, err := url.Parse(file.URL)
	if err != nil {
		return errFetch
	}
	for hop := 0; hop <= 5; hop++ {
		if !validFetchURL(u) {
			return errFetch
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
		if err != nil || len(ips) == 0 {
			return errFetch
		}
		internal := s.c.FetchOrigins[origin(u)]
		for _, ip := range ips {
			if !canDial(ip, internal) {
				return errFetch
			}
		}
		tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, ResponseHeaderTimeout: 30 * time.Second, TLSHandshakeTimeout: 15 * time.Second,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, errFetch
				}
				dialer := net.Dialer{Timeout: 15 * time.Second}
				for _, ip := range ips {
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
				}
				return nil, errFetch
			}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return errFetch
		}
		res, err := tr.RoundTrip(req)
		if err != nil {
			return errFetch
		}
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
			res.Body.Close()
			u, err = res.Location()
			if err != nil {
				return errFetch
			}
			continue
		case 200:
			defer res.Body.Close()
			return s.saveInput(v, file.Name, res.Body, res.ContentLength)
		default:
			res.Body.Close()
			return errFetch
		}
	}
	return errFetch
}

func (s *service) fetch(v taskStatus, files []remoteFile, auto bool, env map[string]string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
		defer cancel()
		select {
		case s.manager.transfers <- struct{}{}:
			defer func() { <-s.manager.transfers }()
		case <-ctx.Done():
			s.endTransfer(v.RequestID, ctx.Err(), false, nil)
			return
		}
		var err error
		for _, file := range files {
			if err = s.download(ctx, v, file); err != nil {
				break
			}
		}
		s.endTransfer(v.RequestID, err, auto, env)
	}()
}
