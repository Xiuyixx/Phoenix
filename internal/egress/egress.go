// Package egress sends quota requests through the same network exit that CPA
// uses for model requests of the same credential.
//
// CPA's model executors pick the credential's proxy_url first, then the global
// proxy-url, then environment proxies, then a direct connection. A credential
// with its own proxy_url is sent through a transport built by CPA's proxyutil;
// every other request goes through host.http.do, which applies the remaining
// steps inside CPA. A proxy_url that cannot be parsed fails the request instead
// of falling back to a direct connection.
package egress

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// HostHTTP is the part of the host API used for requests without a credential proxy.
type HostHTTP interface {
	HTTPDo(ctx context.Context, req pluginapi.HTTPRequest, timeout time.Duration) (pluginapi.HTTPResponse, error)
}

const (
	maxResponseBytes = 4 << 20
	// maxTransports bounds the transports kept for reuse.
	maxTransports = 32
)

// Egress implements quota.Doer.
type Egress struct {
	Host    HostHTTP
	Timeout time.Duration

	mu         sync.Mutex
	transports map[string]*cachedTransport // by the key of proxyKey
	uses       uint64                      // calls of transport, the clock of cachedTransport.used
}

// cachedTransport is a transport and when it was last used.
type cachedTransport struct {
	*http.Transport
	used uint64
}

// Do sends req through the credential proxy when proxyURL is set and through
// host.http.do otherwise.
func (e *Egress) Do(ctx context.Context, proxyURL string, req quota.Request) (quota.Response, error) {
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		resp, err := e.Host.HTTPDo(ctx, pluginapi.HTTPRequest{
			Method:  req.Method,
			URL:     req.URL,
			Headers: req.Header,
			Body:    req.Body,
		}, timeout)
		if err != nil {
			return quota.Response{}, err
		}
		return quota.Response{Status: resp.StatusCode, Header: resp.Headers, Body: resp.Body}, nil
	}

	transport, err := e.transport(proxyURL)
	if err != nil {
		return quota.Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return quota.Response{}, err
	}
	httpReq.Header = req.Header.Clone()
	resp, err := (&http.Client{Transport: transport}).Do(httpReq)
	if err != nil {
		return quota.Response{}, fmt.Errorf("经凭证代理请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return quota.Response{}, err
	}
	return quota.Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// transport returns the transport of proxyURL, shared by the spellings of
// the same address (proxyKey). It keeps the maxTransports used last; a
// request in progress on a dropped one runs to its end.
func (e *Egress) transport(proxyURL string) (*http.Transport, error) {
	key, ok := proxyKey(proxyURL)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uses++
	if ok {
		if cached, hit := e.transports[key]; hit {
			cached.used = e.uses
			return cached.Transport, nil
		}
	}
	transport, mode, err := proxyutil.BuildHTTPTransport(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("凭证 proxy_url 无效，已跳过请求: %s", proxyutil.Redact(proxyURL))
	}
	if transport == nil || mode == proxyutil.ModeInherit {
		return nil, fmt.Errorf("凭证 proxy_url 无效，已跳过请求: %s", proxyutil.Redact(proxyURL))
	}
	if !ok {
		// An address proxyKey cannot spell out is not cached; it is built
		// again for the next request instead of sharing a wrong key.
		return transport, nil
	}
	if len(e.transports) >= maxTransports {
		oldest := ""
		for k, cached := range e.transports {
			if first, hit := e.transports[oldest]; !hit || cached.used < first.used {
				oldest = k
			}
		}
		e.transports[oldest].CloseIdleConnections()
		delete(e.transports, oldest)
	}
	if e.transports == nil {
		e.transports = make(map[string]*cachedTransport)
	}
	e.transports[key] = &cachedTransport{Transport: transport, used: e.uses}
	return transport, nil
}

// proxyKey returns the cache key of proxyURL: "direct" for a direct
// connection, and for an address the address with only the scheme and the
// ASCII letters of the host name in lower case. The user name, password,
// path and query, and the zone of an IPv6 address, may be case-sensitive,
// and lower-casing other letters can turn one host name into another. ok is
// false for an address proxyutil does not accept as a proxy or direct.
func proxyKey(proxyURL string) (key string, ok bool) {
	setting, err := proxyutil.Parse(proxyURL)
	if err != nil {
		return "", false
	}
	switch setting.Mode {
	case proxyutil.ModeDirect:
		return "direct", true
	case proxyutil.ModeProxy:
	default:
		return "", false
	}
	normal := *setting.URL // Parse puts the scheme in lower case.
	host, zone, hasZone := strings.Cut(normal.Host, "%")
	normal.Host = strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, host)
	if hasZone {
		normal.Host += "%" + zone
	}
	return normal.String(), true
}
