package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"claude2api/internal/config"
	"claude2api/internal/repository"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
)

const egressCheckURL = "https://api.ipify.org?format=json"

func ParseEgressURL(raw string) (*url.URL, error) {
	input, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || input.Hostname() == "" || (input.Path != "" && input.Path != "/") || input.RawQuery != "" || input.ForceQuery || input.Fragment != "" {
		return nil, errors.New("请输入代理协议、地址与端口，不要附带路径或查询参数")
	}
	switch input.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("请选择 HTTP、HTTPS 或 SOCKS5 代理")
	}
	if port, err := strconv.Atoi(input.Port()); err != nil || port < 1 || port > 65535 {
		return nil, errors.New("请输入 1 到 65535 之间的代理端口")
	}
	input.Path, input.RawPath = "", ""
	return input, nil
}

// ResolveAccountEgress 不允许已显式选择的出口悄悄降级为全局代理或直连。
func ResolveAccountEgress(account *repository.Account) (string, error) {
	if account == nil || account.EgressProxyID == 0 {
		return config.Get().Proxy, nil
	}
	proxy, err := repository.EgressProxyByID(account.EgressProxyID)
	if err != nil || proxy.URL == "" {
		return "", errors.New("账号所选出口不可用，请在账号管理中重新选择")
	}
	return proxy.URL, nil
}

// CheckEgressIP 只访问固定的公网 IP 查询服务，不带账号 Cookie 或网关密钥。
func CheckEgressIP(ctx context.Context, raw string) (string, error) {
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), tlsclient.WithTimeoutSeconds(8), tlsclient.WithNotFollowRedirects(), tlsclient.WithProxyUrl(raw))
	if err != nil {
		return "", errors.New("无法初始化代理，请检查地址和凭据")
	}
	defer client.CloseIdleConnections()
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, egressCheckURL, nil)
	if err != nil {
		return "", errors.New("无法准备出口检测")
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("暂未连通出口，请检查代理地址、凭据和网络")
	}
	defer resp.Body.Close()
	var data struct {
		IP string `json:"ip"`
	}
	if resp.StatusCode != fhttp.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&data) != nil {
		return "", errors.New("没有取得出口 IP，请确认代理可以访问公网 HTTPS")
	}
	ip, err := netip.ParseAddr(data.IP)
	if err != nil || ip.Zone() != "" {
		return "", errors.New("检测服务没有返回可识别的 IP")
	}
	return ip.String(), nil
}
