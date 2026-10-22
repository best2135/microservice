// Package proxy forwards the public REST API to the service that owns each
// path (domain.Routes). Requests and responses pass through unchanged
// except for the headers a gateway is responsible for.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Register mounts one reverse proxy per route on mux, as "/v1/orders" and
// "/v1/orders/" so neither the collection nor its items fall through. The
// mux pattern doubles as the low-cardinality route label in traces and
// metrics. upstreams maps a service name to its base URL; transport carries
// the trace context onwards (otelhttp).
func Register(mux *http.ServeMux, routes []domain.Route, upstreams map[string]*url.URL, transport http.RoundTripper, logger *slog.Logger) error {
	for _, rt := range routes {
		target, ok := upstreams[rt.Service]
		if !ok {
			return fmt.Errorf("proxy: no upstream URL for service %q (route %s)", rt.Service, rt.Prefix)
		}
		h := newProxy(rt.Service, target, upstreams, transport, logger)
		mux.Handle(rt.Prefix, h)
		mux.Handle(rt.Prefix+"/", h)
	}
	return nil
}

func newProxy(service string, target *url.URL, upstreams map[string]*url.URL, transport http.RoundTripper, logger *slog.Logger) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Rewrite (unlike the old Director) drops incoming X-Forwarded-*
			// headers, so a client can't spoof them; set our own instead.
			pr.SetXForwarded()
			pr.Out.Host = target.Host
			if id := httpx.RequestIDFromContext(pr.In.Context()); id != "" {
				pr.Out.Header.Set(httpx.RequestIDHeader, id)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			rewriteLocation(resp, upstreams)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return // the client went away
			}
			logger.WarnContext(r.Context(), "upstream unavailable",
				slog.String("service", service), slog.Any("error", err))
			w.Header().Set("Retry-After", "1")
			httpx.WriteProblem(w, http.StatusBadGateway, service+" service unavailable, please retry")
		},
	}
}

// rewriteLocation turns an absolute Location pointing at an internal service
// ("http://order:8080/v1/orders/42", from cart's checkout) into a path, so
// clients follow it through the gateway instead of to a host they can't
// reach.
func rewriteLocation(resp *http.Response, upstreams map[string]*url.URL) {
	loc := resp.Header.Get("Location")
	if loc == "" {
		return
	}
	u, err := url.Parse(loc)
	if err != nil || !u.IsAbs() {
		return
	}
	for _, up := range upstreams {
		if strings.EqualFold(u.Host, up.Host) {
			resp.Header.Set("Location", u.RequestURI())
			return
		}
	}
}
