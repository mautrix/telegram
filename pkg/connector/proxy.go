// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 Vladislav Agarkov
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog"
	"golang.org/x/net/proxy"

	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/dcs"
	"go.mau.fi/mautrix-telegram/pkg/gotd/transport"
)

func (tc *TelegramConnector) SupportsProxy() {}

func (tc *TelegramConnector) bridgeProxyEnabled() bool {
	return tc.Bridge.Config.Proxy.IsConfigured()
}

func (tc *TelegramConnector) networkProxyEnabled() bool {
	return tc.Config.ProxyConfig.Type != "" && tc.Config.ProxyConfig.Type != "disabled"
}

func (tc *TelegramConnector) validateProxyConfig() error {
	if tc.bridgeProxyEnabled() && tc.networkProxyEnabled() {
		return errors.New("both the top-level proxy and network.proxy are configured, only one may be set")
	} else if cfg := tc.Bridge.Config.Proxy; cfg.URL != "" && cfg.LookupURL == "" {
		if _, err := proxyDialFuncFromURL(cfg.URL); err != nil {
			return fmt.Errorf("invalid proxy URL: %w", err)
		}
	}
	if tc.Config.ProxyConfig.Type == "mtproxy" && tc.Config.TestDC {
		return errors.New("mtproxy is not supported with test DCs")
	}
	return nil
}

func GetProxyDialFunc(cfg ProxyConfig) (dcs.DialFunc, error) {
	switch cfg.Type {
	// we can't proxy HTTP through mtproxy
	case "disabled", "mtproxy":
		return nil, nil
	case "socks5":
		var auth *proxy.Auth
		if cfg.Username != "" && cfg.Password != "" {
			auth = &proxy.Auth{User: cfg.Username, Password: cfg.Password}
		}
		sock5, err := proxy.SOCKS5("tcp", cfg.Address, auth, proxy.Direct)
		if err != nil {
			return nil, err
		}
		return sock5.(proxy.ContextDialer).DialContext, nil
	default:
		return nil, fmt.Errorf("unsupported proxy type %s", cfg.Type)
	}
}

func GetProxyResolver(cfg ProxyConfig) (dcs.Resolver, error) {
	switch cfg.Type {
	case "disabled", "socks5":
		dialer, err := GetProxyDialFunc(cfg)
		if err != nil {
			return nil, err
		}
		resolver := dcs.Plain(dcs.PlainOptions{Dial: dialer})
		return resolver, nil
	case "mtproxy":
		secret, err := hex.DecodeString(cfg.Password)
		if err != nil {
			return nil, fmt.Errorf("failed to decode secret: %w", err)
		}
		return dcs.MTProxy(cfg.Address, secret, dcs.MTProxyOptions{})
	default:
		return nil, fmt.Errorf("unsupported proxy type %s", cfg.Type)
	}
}

func proxyDialFuncFromURL(proxyURL string) (dcs.DialFunc, error) {
	// Errors must not include the URL, as it may contain credentials.
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil, errors.New("failed to parse proxy URL")
	} else if parsed.Scheme != "socks5" && parsed.Scheme != "socks5h" {
		return nil, fmt.Errorf("unsupported proxy URL scheme %q, only socks5 is supported", parsed.Scheme)
	}
	dialer, err := proxy.FromURL(parsed, proxy.Direct)
	if err != nil {
		return nil, errors.New("failed to create proxy dialer")
	}
	return dialer.(proxy.ContextDialer).DialContext, nil
}

type proxyResolver struct {
	direct   dcs.Resolver
	static   dcs.Resolver
	proxyDCs []int
	getProxy func(ctx context.Context, reason string) (string, error)
	reason   string

	lookupLock sync.Mutex
	lookedUp   atomic.Bool
	cached     atomic.Pointer[dcs.Resolver]
}

func (r *proxyResolver) pick(ctx context.Context, dc int) (*dcs.Resolver, error) {
	if len(r.proxyDCs) > 0 && !slices.Contains(r.proxyDCs, dc) {
		return &r.direct, nil
	} else if r.static != nil {
		return &r.static, nil
	} else if r.getProxy == nil {
		return &r.direct, nil
	} else if cached := r.cached.Load(); cached != nil {
		return cached, nil
	}
	r.lookupLock.Lock()
	defer r.lookupLock.Unlock()
	if cached := r.cached.Load(); cached != nil {
		return cached, nil
	}
	reason := r.reason
	if r.lookedUp.Swap(true) {
		reason = "reconnect"
	}
	proxied, err := r.lookup(ctx, reason)
	if err != nil {
		if ctx.Err() == nil {
			zerolog.Ctx(ctx).Warn().Err(err).Int("dc_id", dc).Str("reason", reason).Msg("Proxy lookup failed, connection will be retried")
		}
		return nil, err
	}
	r.cached.Store(proxied)
	zerolog.Ctx(ctx).Debug().Int("dc_id", dc).Str("reason", reason).Msg("Looked up proxy for Telegram connection")
	return proxied, nil
}

func (r *proxyResolver) lookup(ctx context.Context, reason string) (*dcs.Resolver, error) {
	proxyURL, err := r.getProxy(ctx, reason)
	if err != nil {
		return nil, fmt.Errorf("failed to get proxy address: %w", err)
	}
	dialFunc, err := proxyDialFuncFromURL(proxyURL)
	if err != nil {
		return nil, err
	}
	proxied := dcs.Plain(dcs.PlainOptions{Dial: dialFunc})
	return &proxied, nil
}

func (r *proxyResolver) reset() {
	r.lookedUp.Store(false)
	r.cached.Store(nil)
}

func (r *proxyResolver) dial(ctx context.Context, dc int, fn func(dcs.Resolver) (transport.Conn, error)) (transport.Conn, error) {
	resolver, err := r.pick(ctx, dc)
	if err != nil {
		return nil, err
	}
	conn, err := fn(*resolver)
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) && r.cached.CompareAndSwap(resolver, nil) {
		zerolog.Ctx(ctx).Debug().Err(err).Int("dc_id", dc).Msg("Dial through proxy failed, dropping cached proxy")
	}
	return conn, err
}

func (r *proxyResolver) Primary(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.dial(ctx, dc, func(resolver dcs.Resolver) (transport.Conn, error) {
		return resolver.Primary(ctx, dc, list)
	})
}

func (r *proxyResolver) MediaOnly(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.dial(ctx, dc, func(resolver dcs.Resolver) (transport.Conn, error) {
		return resolver.MediaOnly(ctx, dc, list)
	})
}

func (r *proxyResolver) CDN(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.dial(ctx, dc, func(resolver dcs.Resolver) (transport.Conn, error) {
		return resolver.CDN(ctx, dc, list)
	})
}

func (tc *TelegramConnector) newProxyResolver(reason string) (*proxyResolver, error) {
	r := &proxyResolver{
		direct:   dcs.Plain(dcs.PlainOptions{}),
		proxyDCs: tc.Config.ProxyDCs,
		reason:   reason,
	}
	if tc.networkProxyEnabled() {
		static, err := GetProxyResolver(tc.Config.ProxyConfig)
		if err != nil {
			return nil, err
		}
		r.static = static
	} else if tc.bridgeProxyEnabled() {
		r.getProxy = tc.Bridge.GetProxy
	}
	return r, nil
}

func (tc *TelegramConnector) getBotAPIHTTPClient(ctx context.Context) (*http.Client, error) {
	var dialFunc dcs.DialFunc
	var err error
	switch {
	case len(tc.Config.ProxyDCs) > 0:
	case tc.networkProxyEnabled():
		dialFunc, err = GetProxyDialFunc(tc.Config.ProxyConfig)
	case tc.bridgeProxyEnabled():
		var proxyURL string
		proxyURL, err = tc.Bridge.GetProxy(ctx, "login")
		if err != nil {
			return nil, fmt.Errorf("failed to get proxy address: %w", err)
		}
		dialFunc, err = proxyDialFuncFromURL(proxyURL)
	}
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: &http.Transport{DialContext: dialFunc}}, nil
}
