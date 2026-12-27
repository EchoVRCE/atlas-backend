package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// locationIPEnv names a public address whose location stands for every game server that registers from a private
// one (a LAN, loopback or CGNAT address). Unset: Atlas's own public address, asked once from ip-api.com (the same
// service the IP info cache already uses).
const locationIPEnv = "EVR_LOCATION_IP"

// A game server on Atlas's LAN registers with a private address. The IP info cache answers a private address with
// an empty stub on purpose, so such a server had no country, region or city: the Discord pickers showed "--" for
// it. Its location is the network's, so the lookup takes a public address of that network instead (only the
// lookup: the endpoint players connect to is unchanged).
func (p *EvrPipeline) locationLookupIP(ctx context.Context, logger *zap.Logger, ip net.IP) string {
	if ip == nil || !isReservedIP(ip) {
		return ip.String()
	}
	if p.config != nil {
		if v := strings.TrimSpace(p.config.GetRuntime().Environment[locationIPEnv]); v != "" {
			if parsed := net.ParseIP(v); parsed != nil && !isReservedIP(parsed) {
				return parsed.String()
			}
			logger.Warn("EVR_LOCATION_IP is not a public address; ignored", zap.String("value", v))
		}
	}
	if own := ownPublicIP(ctx, logger); own != "" {
		return own
	}
	return ip.String()
}

func isReservedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsPrivate() || ip.IsUnspecified() || cgnatNet.Contains(ip)
}

var cgnatNet = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

var ownIP struct {
	sync.Mutex
	ip      string
	retryAt time.Time
}

// ownPublicIP is Atlas's own public address: asked once, kept for the process's life; a failed ask is retried
// after ten minutes, not on every registration.
func ownPublicIP(ctx context.Context, logger *zap.Logger) string {
	ownIP.Lock()
	defer ownIP.Unlock()
	if ownIP.ip != "" || time.Now().Before(ownIP.retryAt) {
		return ownIP.ip
	}
	ip, err := askOwnPublicIP(ctx)
	if err != nil || ip == "" {
		ownIP.retryAt = time.Now().Add(10 * time.Minute)
		logger.Warn("Could not learn Atlas's public address; LAN game servers stay without a location (set EVR_LOCATION_IP)", zap.Error(err))
		return ""
	}
	ownIP.ip = ip
	logger.Info("LAN game servers are located by Atlas's public address", zap.String("ip", ip))
	return ip
}

var ownIPURL = "http://ip-api.com/json/?fields=status,query"

func askOwnPublicIP(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ownIPURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var body struct {
		Status string `json:"status"`
		Query  string `json:"query"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4096)).Decode(&body); err != nil {
		return "", err
	}
	ip := net.ParseIP(body.Query)
	if body.Status != "success" || ip == nil || isReservedIP(ip) {
		return "", nil
	}
	return ip.String(), nil
}
