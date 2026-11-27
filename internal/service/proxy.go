package service

import (
	"errors"
	"net/http"
	"sync"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

type ProxyRoundTripper struct {
	mu      sync.Mutex
	clients map[uint]mirrorClient
	resolve func(*http.Request) (uint, string, error)
}

type mirrorClient struct {
	client tlsclient.HttpClient
	proxy  string
}

func NewProxyRoundTripper(resolve func(*http.Request) (uint, string, error)) *ProxyRoundTripper {
	return &ProxyRoundTripper{clients: make(map[uint]mirrorClient), resolve: resolve}
}

func (p *ProxyRoundTripper) clientForRoute(id uint, proxy string) (tlsclient.HttpClient, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	previous := p.clients[id]
	if previous.client != nil && previous.proxy == proxy {
		return previous.client, nil
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithTimeoutSeconds(3600),
		tlsclient.WithProxyUrl(proxy),
		tlsclient.WithNotFollowRedirects())
	if err != nil {
		return nil, errors.New("无法初始化镜像出口，请检查代理配置")
	}
	if previous.client != nil {
		previous.client.CloseIdleConnections()
	} else if len(p.clients) >= 64 {
		for oldID, old := range p.clients {
			old.client.CloseIdleConnections()
			delete(p.clients, oldID)
			break
		}
	}
	p.clients[id] = mirrorClient{client: client, proxy: proxy}
	return client, nil
}

func (p *ProxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	id, proxy, err := p.resolve(req)
	if err != nil {
		return nil, err
	}
	client, err := p.clientForRoute(id, proxy)
	if err != nil {
		return nil, err
	}
	fr, err := fhttp.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), req.Body)
	if err != nil {
		return nil, err
	}
	for k, values := range req.Header {
		for _, value := range values {
			fr.Header.Add(k, value)
		}
	}
	fr.Host, fr.ContentLength = req.Host, req.ContentLength
	resp, err := client.Do(fr)
	if err != nil {
		if proxy != "" && req.Context().Err() == nil {
			return nil, errors.New("镜像请求暂未连通，请检查账号的出口代理")
		}
		return nil, err
	}
	h := http.Header{}
	for k, values := range resp.Header {
		for _, value := range values {
			h.Add(k, value)
		}
	}
	return &http.Response{Status: resp.Status, StatusCode: resp.StatusCode, Proto: resp.Proto,
		ProtoMajor: resp.ProtoMajor, ProtoMinor: resp.ProtoMinor, Header: h, Body: resp.Body,
		ContentLength: resp.ContentLength, Request: req}, nil
}
