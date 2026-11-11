package s3original

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// s3Client is a deliberately small S3 REST client. It implements only the
// operations the original store needs (PUT/GET/DELETE) and never lists the
// bucket. Signing is self-contained SigV4 so the package does not depend on an
// AWS SDK.
type s3Client struct {
	endpoint       *url.URL
	bucket, region string
	accessKey      string
	secretKey      string
	sessionToken   string
	forcePathStyle bool
	client         *http.Client
	now            func() time.Time
}

func newS3Client(cfg Config) (*s3Client, error) {
	u, e := url.Parse(cfg.Endpoint)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, ports.ErrInvalid
	}
	cl := &http.Client{Timeout: 5 * time.Minute}
	if cfg.Client != nil {
		*cl = *cfg.Client
	}
	if cl.Timeout == 0 {
		cl.Timeout = 5 * time.Minute
	}
	// Redirects would turn a signed S3 request into an unsigned one. Fail
	// instead of silently retrying against a different location.
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &s3Client{
		endpoint:       u,
		bucket:         cfg.Bucket,
		region:         cfg.Region,
		accessKey:      cfg.AccessKey,
		secretKey:      cfg.SecretKey,
		sessionToken:   cfg.SessionToken,
		forcePathStyle: cfg.ForcePathStyle,
		client:         cl,
		now:            cfg.Now,
	}, nil
}

func awsEncode(s string, slash bool) string {
	var b strings.Builder
	const h = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.~", rune(c)) || slash && c == '/' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(h[c>>4])
			b.WriteByte(h[c&15])
		}
	}
	return b.String()
}

func hmac256(key []byte, value string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(value))
	return m.Sum(nil)
}

func hexHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (c *s3Client) sign(r *http.Request, payloadHash string) {
	now := c.now().UTC()
	date := now.Format("20060102")
	stamp := now.Format("20060102T150405Z")
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if c.sessionToken != "" {
		r.Header.Set("X-Amz-Security-Token", c.sessionToken)
	}
	headers := map[string]string{"host": r.URL.Host}
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var canonical strings.Builder
	for _, k := range keys {
		canonical.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(keys, ";")
	scope := date + "/" + c.region + "/s3/aws4_request"
	request := r.Method + "\n" + r.URL.EscapedPath() + "\n" + strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20") + "\n" + canonical.String() + "\n" + signed + "\n" + payloadHash
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hexHash(request)
	k := hmac256([]byte("AWS4"+c.secretKey), date)
	k = hmac256(k, c.region)
	k = hmac256(k, "s3")
	k = hmac256(k, "aws4_request")
	signature := hex.EncodeToString(hmac256(k, toSign))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.accessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
}

func validS3Key(key string) bool {
	if key == "" || len(key) > 1024 || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (c *s3Client) do(ctx context.Context, method, key string, body io.Reader, size int64, payloadHash string, headers http.Header) (*http.Response, error) {
	if !validS3Key(key) {
		return nil, ports.ErrInvalid
	}
	u := *c.endpoint
	if c.forcePathStyle {
		u.Path = strings.TrimRight(u.Path, "/") + "/" + c.bucket + "/" + key
	} else {
		u.Host = c.bucket + "." + u.Host
		u.Path = strings.TrimRight(u.Path, "/") + "/" + key
	}
	u.RawPath = awsEncode(u.Path, true)
	r, e := http.NewRequestWithContext(ctx, method, u.String(), body)
	if e != nil {
		return nil, e
	}
	r.ContentLength = size
	if headers != nil {
		r.Header = headers.Clone()
	}
	c.sign(r, payloadHash)
	resp, e := c.client.Do(r)
	if e != nil {
		cause := ports.ErrUnavailable
		if method == http.MethodPut {
			// A failed PUT may still have been applied by the server. Callers
			// must reconcile before retrying rather than assume it did not land.
			cause = ports.ErrOutcomeUnknown
		}
		return nil, &ports.DependencyError{Dependency: "original_s3", Operation: method, Code: "transport_error", Cause: cause}
	}
	return resp, nil
}

func s3Error(resp *http.Response, method string) error {
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	var cause error
	switch {
	case resp.StatusCode == http.StatusNotFound:
		cause = ports.ErrNotFound
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		cause = ports.ErrConflict
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		cause = ports.ErrUnauthorized
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// A range starting at or beyond EOF is unsatisfiable, matching the
		// local adapter's ErrInvalid rather than a retryable dependency error.
		cause = ports.ErrInvalid
	case resp.StatusCode == http.StatusNotImplemented:
		cause = ports.ErrUnverified
	default:
		cause = ports.ErrUnavailable
	}
	return &ports.DependencyError{Dependency: "original_s3", Operation: method, Code: "http_error", Status: resp.StatusCode, Cause: cause}
}

func (c *s3Client) putBytes(ctx context.Context, key string, body []byte, contentType string) error {
	sum := sha256.Sum256(body)
	return c.putReader(ctx, key, bytes.NewReader(body), int64(len(body)), hex.EncodeToString(sum[:]), contentType)
}

func (c *s3Client) putFile(ctx context.Context, key string, body io.Reader, size int64, sha256Hex, contentType string) error {
	if size < 0 || len(sha256Hex) != sha256.Size*2 {
		return ports.ErrInvalid
	}
	if _, e := hex.DecodeString(sha256Hex); e != nil {
		return ports.ErrInvalid
	}
	return c.putReader(ctx, key, body, size, sha256Hex, contentType)
}

func (c *s3Client) putReader(ctx context.Context, key string, body io.Reader, size int64, payloadHash, contentType string) error {
	if size == 0 {
		// A non-nil reader with an unknown length would make net/http use
		// chunked transfer encoding. S3 needs an explicit empty payload.
		body = http.NoBody
	}
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	h.Set("X-Amz-Meta-Sha256", payloadHash)
	resp, e := c.do(ctx, http.MethodPut, key, body, size, payloadHash, h)
	if e != nil {
		return e
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3Error(resp, http.MethodPut)
	}
	resp.Body.Close()
	return nil
}

// get returns the raw 200/206 response so the caller can enforce the exact
// range metadata it expects. Any non-success status is mapped and closed here.
func (c *s3Client) get(ctx context.Context, key string, br *ports.ByteRange) (*http.Response, error) {
	h := http.Header{}
	if br != nil {
		if br.Start < 0 || br.End < -1 || (br.End >= 0 && br.End < br.Start) {
			return nil, ports.ErrInvalid
		}
		v := "bytes=" + strconv.FormatInt(br.Start, 10) + "-"
		if br.End >= 0 {
			v += strconv.FormatInt(br.End, 10)
		}
		h.Set("Range", v)
	}
	resp, e := c.do(ctx, http.MethodGet, key, nil, 0, hexHash(""), h)
	if e != nil {
		return nil, e
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, s3Error(resp, http.MethodGet)
	}
	return resp, nil
}

func (c *s3Client) getBytes(ctx context.Context, key string, limit int64) ([]byte, error) {
	resp, e := c.get(ctx, key, nil)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ports.ErrIntegrity
	}
	if limit <= 0 {
		limit = 4 << 20
	}
	if resp.ContentLength > limit {
		return nil, ports.ErrLimit
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if e != nil {
		return nil, &ports.DependencyError{Dependency: "original_s3", Operation: http.MethodGet, Code: "read_error", Cause: ports.ErrUnavailable}
	}
	if int64(len(b)) > limit {
		return nil, ports.ErrLimit
	}
	return b, nil
}

func (c *s3Client) delete(ctx context.Context, key string) error {
	resp, e := c.do(ctx, http.MethodDelete, key, nil, 0, hexHash(""), nil)
	if e != nil {
		return e
	}
	// S3 DELETE is idempotent. A missing object means the desired state is
	// already reached.
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3Error(resp, http.MethodDelete)
	}
	resp.Body.Close()
	return nil
}
