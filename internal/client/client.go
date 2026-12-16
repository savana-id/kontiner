// Package client talks to the master API over mTLS for the operator CLI and CI.
//
// Connection settings come from flags, falling back to a named context in the
// config file (~/.kontiner/config.json). A context points at a credentials
// directory as written by `kt master user create --out DIR`
// (ca.crt, client.crt, client.key).
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Context is one saved API endpoint and identity.
type Context struct {
	Server      string `json:"server"`
	Credentials string `json:"credentials"` // directory with ca.crt, client.crt, client.key
}

// Config is the CLI config file.
type Config struct {
	Current  string             `json:"current,omitempty"`
	Contexts map[string]Context `json:"contexts"`
}

// DefaultConfigPath is $KONTINER_CONFIG or ~/.kontiner/config.json.
func DefaultConfigPath() string {
	if p := os.Getenv("KONTINER_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".kontiner/config.json"
	}
	return filepath.Join(home, ".kontiner", "config.json")
}

// LoadConfig reads the config; a missing file is an empty config.
func LoadConfig(path string) (*Config, error) {
	c := &Config{Contexts: map[string]Context{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Contexts == nil {
		c.Contexts = map[string]Context{}
	}
	return c, nil
}

// Save writes the config atomically with mode 0600.
func (c *Config) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Names lists contexts in order.
func (c *Config) Names() []string {
	var n []string
	for k := range c.Contexts {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// Options are the connection flags; empty fields fall back to the context.
type Options struct {
	ConfigPath string
	Context    string
	Server     string
	CAFile     string
	CertFile   string
	KeyFile    string
}

// ErrNoServer means neither flags nor a context name the API.
var ErrNoServer = errors.New("no API server: pass --server or add a context with `kt context add`")

// Resolve fills Options from the config file.
func (o Options) Resolve() (Options, error) {
	path := o.ConfigPath
	if path == "" {
		path = DefaultConfigPath()
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return o, err
	}
	name := o.Context
	if name == "" {
		name = cfg.Current
	}
	if name != "" {
		ctx, ok := cfg.Contexts[name]
		if !ok {
			if o.Context != "" {
				return o, fmt.Errorf("context %q not found in %s", name, path)
			}
		} else {
			if o.Server == "" {
				o.Server = ctx.Server
			}
			if ctx.Credentials != "" {
				if o.CAFile == "" {
					o.CAFile = filepath.Join(ctx.Credentials, "ca.crt")
				}
				if o.CertFile == "" {
					o.CertFile = filepath.Join(ctx.Credentials, "client.crt")
				}
				if o.KeyFile == "" {
					o.KeyFile = filepath.Join(ctx.Credentials, "client.key")
				}
			}
		}
	}
	if o.Server == "" {
		return o, ErrNoServer
	}
	if o.CAFile == "" || o.CertFile == "" || o.KeyFile == "" {
		return o, errors.New("credentials missing: pass --ca-file, --cert-file, --key-file or use a context with --credentials")
	}
	return o, nil
}

// Client calls the API.
type Client struct {
	base string
	http *http.Client
}

// New builds a client from resolved options.
func New(o Options) (*Client, error) {
	u, err := url.Parse(o.Server)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("server %q must be an https:// URL", o.Server)
	}
	caPEM, err := os.ReadFile(o.CAFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%s: no certificate", o.CAFile)
	}
	if err := privateKeyFile(o.KeyFile); err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
	if err != nil {
		return nil, err
	}
	// The server is verified against the cluster CA only (never the
	// system roots), and its certificate must name the host in the URL:
	// for https://203.0.113.10:9433 an IP SAN of 203.0.113.10. There is no
	// option to skip verification, no proxy, and no redirect is followed.
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13},
		Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second}
	hc := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		return fmt.Errorf("the API redirected to %s: refused (the client never follows redirects)", req.URL.Redacted())
	}}
	return &Client{base: u.Scheme + "://" + u.Host, http: hc}, nil
}

// WithResponseTimeout returns a client that waits up to d for the API to
// start answering, for calls that take longer than usual (kt exec). The
// default is 30s.
func (c *Client) WithResponseTimeout(d time.Duration) *Client {
	hc := *c.http
	if tr, ok := c.http.Transport.(*http.Transport); ok {
		tr = tr.Clone()
		tr.ResponseHeaderTimeout = d
		hc.Transport = tr
	}
	return &Client{base: c.base, http: &hc}
}

// privateKeyFile refuses a client key that others can read: it must be
// mode 0600 (or stricter) as `kt master user create` writes it.
func privateKeyFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is readable by others (mode %04o): run chmod 600 %s", path, fi.Mode().Perm(), path)
	}
	return nil
}

// APIError is a typed API error response.
type APIError struct {
	Status   int
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Problems []string `json:"problems"`
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("%s (%d %s)", e.Message, e.Status, e.Code)
	for _, p := range e.Problems {
		msg += "\n  - " + p
	}
	return msg
}

// Unauthorized reports a rejected identity.
func (e *APIError) Unauthorized() bool { return e.Status == 401 || e.Status == 403 }

// TransportError wraps a failure to reach the API (network, TLS).
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "cannot reach the API: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// Do sends a request and decodes a 2xx JSON reply into out.
func (c *Client) Do(ctx context.Context, method, path string, header http.Header, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := c.http.Do(req)
	if err != nil {
		return &TransportError{err}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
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
	return json.Unmarshal(raw, out)
}

// JSON sends v as a JSON body.
func (c *Client) JSON(ctx context.Context, method, path string, v, out any) error {
	var body io.Reader
	if v != nil {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	return c.Do(ctx, method, path, http.Header{"Content-Type": {"application/json"}}, body, out)
}

// Stream sends a request whose body and response both stay open for as
// long as ctx lasts (an interactive kt exec session): body is read while
// the response is being read. headerWait bounds the wait for the answer to
// begin. A non-2xx answer is returned as *APIError.
func (c *Client) Stream(ctx context.Context, path, contentType string, body io.Reader, headerWait time.Duration) (io.ReadCloser, error) {
	hc := c.WithResponseTimeout(headerWait).http
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	res, err := hc.Do(req)
	if err != nil {
		return nil, &TransportError{err}
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		var wrap struct {
			Error APIError `json:"error"`
		}
		if json.Unmarshal(raw, &wrap) != nil || wrap.Error.Code == "" {
			wrap.Error = APIError{Code: "unknown", Message: http.StatusText(res.StatusCode)}
		}
		wrap.Error.Status = res.StatusCode
		return nil, &wrap.Error
	}
	return res.Body, nil
}
