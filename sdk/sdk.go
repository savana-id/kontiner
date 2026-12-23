// Package sdk is the public Go client for the Kontiner API (version v1).
//
// It applies Box manifests and waits for operations, changes and lists what
// runs, and reads recent logs. All calls take
// a context.Context; API failures are *APIError values that match the
// sentinel errors below with errors.Is.
//
//	c, err := sdk.New(sdk.Config{Server: "https://203.0.113.10:6443",
//		CACertPEM: ca, CertPEM: cert, KeyPEM: key})
//	res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{})
//	res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{})
//	if res.Phase != sdk.PhaseSucceeded { ... }
//
// Mutations carry an idempotency key, generated when the caller gives none
// and reused for every retry of that call, so a request that reached the
// master before the connection failed is never applied twice. To retry
// across process restarts, pass your own key (for example the commit SHA).
package sdk

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// APIVersion is the API version this package speaks.
const APIVersion = "v1"

// Config connects a Client. The API uses mutual TLS: the cluster CA
// verifies the server, and a client certificate (an operator or deployer
// identity from `kt master user create`) identifies the caller.
type Config struct {
	// Server is the API URL, https://host[:port]; a path is not allowed.
	Server string
	// CACertPEM, CertPEM and KeyPEM are the cluster CA and the client
	// identity (see ConfigFromFiles). Ignored when TLSConfig is set.
	CACertPEM, CertPEM, KeyPEM []byte
	// TLSConfig, when set, is used as is (it must hold a client
	// certificate and trust the cluster CA).
	TLSConfig *tls.Config
	// Timeout bounds each HTTP request (default 30s). Waiting for an
	// operation is bounded by its context instead.
	Timeout time.Duration
	// Retries is how many times a call is retried after a transport
	// failure (default 2; negative: none). API errors are never retried.
	Retries int
	// UserAgent is sent with each request (default kontiner-go-sdk/v1).
	UserAgent string
}

// ConfigFromFiles reads the CA and client identity from PEM files, as
// written by `kt master user create` (ca.crt, client.crt, client.key).
func ConfigFromFiles(server, caFile, certFile, keyFile string) (Config, error) {
	cfg := Config{Server: server}
	var err error
	if cfg.CACertPEM, err = os.ReadFile(caFile); err != nil {
		return Config{}, err
	}
	if cfg.CertPEM, err = os.ReadFile(certFile); err != nil {
		return Config{}, err
	}
	if cfg.KeyPEM, err = os.ReadFile(keyFile); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Client calls the Kontiner API. It is safe for concurrent use.
type Client struct {
	base    string
	http    *http.Client
	retries int
	agent   string
}

// New validates cfg and returns a client. It does not contact the server.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Server)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return nil, fmt.Errorf("sdk: server %q must be https://host[:port]", cfg.Server)
	}
	tc := cfg.TLSConfig
	if tc == nil {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.CACertPEM) {
			return nil, errors.New("sdk: CACertPEM holds no certificate")
		}
		pair, err := tls.X509KeyPair(cfg.CertPEM, cfg.KeyPEM)
		if err != nil {
			return nil, fmt.Errorf("sdk: client identity: %w", err)
		}
		tc = &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	retries := cfg.Retries
	if retries == 0 {
		retries = 2
	} else if retries < 0 {
		retries = 0
	}
	agent := cfg.UserAgent
	if agent == "" {
		agent = "kontiner-go-sdk/" + APIVersion
	}
	tr := &http.Transport{TLSClientConfig: tc, TLSHandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	hc := &http.Client{Transport: tr, Timeout: timeout,
		// The API never redirects; following one would send the request
		// (and its body) somewhere unverified.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Client{base: "https://" + u.Host, http: hc, retries: retries, agent: agent}, nil
}

// Error sentinels; an *APIError matches the one for its code.
var (
	ErrInvalid         = errors.New("invalid request")
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict") // e.g. another operation runs on the Box, or a key reused for another request
	ErrIncompatible    = errors.New("incompatible version")
	// ErrPrecondition: the Box changed since the revision the call was
	// conditioned on (PatchOptions.IfRevision). It also matches ErrConflict.
	ErrPrecondition = errors.New("precondition failed")
)

// APIError is an error response from the API.
type APIError struct {
	Status   int      // HTTP status
	Code     string   `json:"code"` // invalid, unauthenticated, forbidden, not_found, conflict, incompatible_version, internal
	Message  string   `json:"message"`
	Problems []string `json:"problems,omitempty"` // every problem of an invalid manifest
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("kontiner API: %s (%d %s)", e.Message, e.Status, e.Code)
	for _, p := range e.Problems {
		msg += "\n  - " + p
	}
	return msg
}

// Is matches the sentinel for the error's code.
func (e *APIError) Is(target error) bool {
	switch e.Code {
	case "invalid":
		return target == ErrInvalid
	case "unauthenticated":
		return target == ErrUnauthenticated
	case "forbidden":
		return target == ErrForbidden
	case "not_found":
		return target == ErrNotFound
	case "conflict":
		return target == ErrConflict || (target == ErrPrecondition && e.Status == http.StatusPreconditionFailed)
	case "incompatible_version":
		return target == ErrIncompatible
	}
	return false
}

// TransportError is a failure to reach the API or read its reply (network,
// TLS). Calls retry these before returning one.
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "kontiner API unreachable: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// do sends one request (retrying transport failures) and decodes a 2xx
// JSON reply into out. body is resent on each attempt.
func (c *Client) do(ctx context.Context, method, path string, header http.Header, body []byte, out any) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = c.once(ctx, method, path, header, body, out)
		var te *TransportError
		if err == nil || !errors.As(err, &te) || attempt >= c.retries || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
}

func (c *Client) once(ctx context.Context, method, path string, header http.Header, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", c.agent)
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &TransportError{err}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return &TransportError{err}
	}
	if res.StatusCode/100 != 2 {
		var wrap struct {
			Error APIError `json:"error"`
		}
		if json.Unmarshal(raw, &wrap) != nil || wrap.Error.Code == "" {
			wrap.Error = APIError{Code: "unknown", Message: http.StatusText(res.StatusCode)}
		}
		wrap.Error.Status = res.StatusCode
		return &wrap.Error
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("kontiner API: unexpected reply to %s %s: %w", method, path, err)
	}
	return nil
}

// NewIdempotencyKey returns a random key for a mutation.
func NewIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "sdk-" + hex.EncodeToString(b)
}
