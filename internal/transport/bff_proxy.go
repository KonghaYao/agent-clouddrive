package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/bff"
	"github.com/agentclouddrive/agent-clouddrive/internal/domain"
	"github.com/cloudwego/hertz/pkg/app"
)

const (
	bffProxyPrefix           = "/drive/bff/v1"
	bffProxyMaxRequestBytes  = 64 << 20
	bffProxyMaxResponseBytes = 20 << 30
)

type bffProxy struct {
	api      *API
	upstream *url.URL
	client   *http.Client
}

func privateUpstream(raw string) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, bff.ErrUnavailable
	}
	host := u.Hostname()
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || (!ip.IsLoopback() && !ip.IsPrivate()) {
			return nil, bff.ErrUnavailable
		}
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

func newBFFProxy(api *API, upstream string) (*bffProxy, error) {
	target, e := privateUpstream(upstream)
	if e != nil {
		return nil, e
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Fixed private upstream only: never send it through an environment proxy.
	transport.Proxy = nil
	// The proxy forwards bytes; do not silently decompress an upstream body.
	transport.DisableCompression = true
	client := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &bffProxy{api: api, upstream: target, client: client}, nil
}

func proxyTargetPath(original string) (string, bool) {
	decoded, e := url.PathUnescape(original)
	if e != nil || !strings.HasPrefix(decoded, bffProxyPrefix) {
		return "", false
	}
	suffix := strings.TrimPrefix(decoded, bffProxyPrefix)
	if suffix != "" && !strings.HasPrefix(suffix, "/") {
		return "", false
	}
	clean := path.Clean("/v2" + suffix)
	if clean != "/v2" && !strings.HasPrefix(clean, "/v2/") {
		return "", false
	}
	return clean, true
}

func (p *bffProxy) serve(ctx context.Context, c *app.RequestContext) {
	method := string(c.Method())
	safe := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
	sessionID := string(c.Cookie(bff.SessionCookieName))
	token, e := p.api.BFF.Authorize(ctx, sessionID, string(c.GetHeader("X-CSRF-Token")), !safe)
	if e != nil {
		// Session/CSRF cookies are written only by a successful login callback.
		// A late 401 must not clear cookies created by another tab.
		p.api.bffError(c, e)
		return
	}
	targetPath, ok := proxyTargetPath(string(c.Request.URI().PathOriginal()))
	if !ok {
		c.JSON(http.StatusNotFound, map[string]any{"error": domain.NewError(domain.NotFound, "not found")})
		return
	}
	body, e := readProxyBody(c)
	if errors.Is(e, errProxyBodyTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, map[string]any{"error": domain.NewError(domain.UploadTooLarge, "BFF request body is too large")})
		return
	}
	if e != nil {
		c.JSON(http.StatusBadRequest, map[string]any{"error": domain.NewError(domain.InvalidArgument, "invalid BFF request body")})
		return
	}
	target := *p.upstream
	target.Path = targetPath
	target.RawQuery = string(c.Request.URI().QueryString())
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	request, e := http.NewRequestWithContext(ctx, method, target.String(), bodyReader)
	if e != nil {
		p.api.bffError(c, bff.ErrUnavailable)
		return
	}
	for _, name := range []string{
		"Accept", "Accept-Language", "Content-Type", "Range", "If-Match", "If-None-Match",
		"If-Range", "Cache-Control", "Tus-Resumable", "Upload-Offset", "Upload-Length",
		"Upload-Metadata", "X-Requested-With",
	} {
		if value := c.GetHeader(name); len(value) > 0 {
			request.Header.Set(name, string(value))
		}
	}
	// Client Authorization, cookies and CSRF are never forwarded.
	request.Header.Set("Authorization", "Bearer "+token)
	if method == http.MethodPost && strings.HasSuffix(targetPath, "/approve") {
		request.Header.Set(bff.InteractiveProofHeader, p.api.BFF.InteractiveProof(method, targetPath))
	}
	request.Host = p.upstream.Host
	response, e := p.client.Do(request)
	if e != nil {
		p.api.bffError(c, bff.ErrUnavailable)
		return
	}
	if response.StatusCode == http.StatusUnauthorized {
		response.Body.Close()
		_ = p.api.BFF.Invalidate(ctx, sessionID)
		p.api.bffError(c, bff.ErrUnauthenticated)
		return
	}
	if response.StatusCode >= http.StatusInternalServerError {
		response.Body.Close()
		c.JSON(http.StatusBadGateway, map[string]any{"error": domain.NewError(domain.DependencyUnavailable, "upstream unavailable")})
		return
	}
	size := response.ContentLength
	if size > bffProxyMaxResponseBytes || size < -1 {
		response.Body.Close()
		c.JSON(http.StatusBadGateway, map[string]any{"error": domain.NewError(domain.DependencyUnavailable, "upstream response is too large")})
		return
	}
	var responseReader io.Reader = response.Body
	if size < 0 {
		responseReader = io.LimitReader(response.Body, bffProxyMaxResponseBytes+1)
	}
	for _, name := range []string{
		"Content-Type", "Content-Encoding", "Content-Disposition", "Content-Range", "Accept-Ranges",
		"ETag", "Last-Modified", "Location", "Tus-Resumable",
		"Upload-Offset", "Upload-Length",
	} {
		if value := response.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
	c.Response.SetStatusCode(response.StatusCode)
	c.Response.SetBodyStream(responseReader, int(size))
}

var errProxyBodyTooLarge = errors.New("bff proxy body too large")

func readProxyBody(c *app.RequestContext) ([]byte, error) {
	var reader io.Reader = c.RequestBodyStream()
	if reader == nil {
		reader = bytes.NewReader(c.Request.Body())
	}
	body, e := io.ReadAll(io.LimitReader(reader, bffProxyMaxRequestBytes+1))
	if e != nil {
		return nil, e
	}
	if len(body) > bffProxyMaxRequestBytes {
		return nil, errProxyBodyTooLarge
	}
	return body, nil
}
