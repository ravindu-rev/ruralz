// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package vault is the Node's HashiCorp Vault client, the secretRef
// provider vault (docs/architecture/08-security-and-identity.md
// "Secrets"): Ruralz code on net/http against Vault's HTTP API, linking no
// Vault SDK. ruralz ai calibrate reads the credentials of the providers it
// calls with it too, under the same settings (ParseSettings), and follows
// none.
//
// # Authentication
//
// The Node authenticates by the method RURALZ_VAULT_AUTH chooses, at the
// mount RURALZ_VAULT_AUTH_PATH names (by default the method's name):
//
//   - kubernetes logs in with the Pod's service account token, read anew
//     at each login, for RURALZ_VAULT_ROLE;
//   - approle logs in with the role ID and secret ID files, read anew at
//     each login;
//   - token uses the token a Vault Agent sink writes, read again before
//     each request, and looks each new token up to learn its lifetime; the
//     agent renews it.
//
// A login token is renewed at two thirds of its TTL; one that cannot be
// renewed, or can no longer be extended, is replaced by a new login at
// that time, and a request Vault refuses with 403 logs in again (or reads
// the token file again) and is sent once more. Leases belong to the token
// that read them, so a lease whose token cannot outlive it is re-read
// before that token ends (Lifetimes).
//
// # Reading
//
// Read sends GET /v1/<name>: name is the API path after /v1/, as `vault
// read` takes it, such as secret/data/app for KV version 2 or
// database/creds/app for a dynamic secret. It must lie under a
// RURALZ_VAULT_ALLOWED_PREFIXES prefix, segment-aligned, and no segment
// may be named auth, sys, identity or cubbyhole, Vault's own mounts, which
// hold the Node's token and Vault's configuration, wherever a Vault
// Enterprise namespace prefix puts them. A response whose data holds a
// data and a metadata object is KV version 2, and the values are its
// data.data members, else the data members; only string members are
// values, as a file reference's JSON member must be a string. A deleted or
// destroyed current KV version 2 version is a failure.
//
// # Lifetimes
//
// Follow keeps one secret current. A renewable lease is renewed at two
// thirds of its duration, asking for the same duration again; once Vault
// grants less, or the lease is not renewable, the secret is read again at
// two thirds of what is left, which gives new credentials. A secret
// without a lease, such as a KV one, is read again every KVInterval. A
// lease whose token ends first is read again at two thirds of the time the
// token has left. Every re-read is observed; a failed re-read is observed
// and tried again after a delay doubling from RetryInitial to RetryMax,
// and a failed renewal is tried again so until the lease ends, then the
// secret is read again.
//
// # Transport
//
// Every request goes to RURALZ_VAULT_ADDR over verified TLS (TLS 1.2 or
// newer, against RURALZ_VAULT_CA_FILE when set, else the system roots),
// within RequestTimeout, its response body within MaxBodyBytes. The client
// follows no redirect: a standby's redirect would send the token to
// another address. Errors name the path, the status and a fixed reason,
// never a response body, a token or a value.
package vault

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Defaults and limits (docs/architecture/08-security-and-identity.md
// "Secrets").
const (
	// RequestTimeout bounds each request: 5 s (target).
	RequestTimeout = 5 * time.Second
	// MaxBodyBytes caps each response body: 4 MiB, the resolver's value
	// cap.
	MaxBodyBytes = 4 << 20
	// KVInterval is how often a secret without a lease is read again: 5
	// minutes (target), Vault Agent's default.
	KVInterval = 5 * time.Minute
	// RetryInitial and RetryMax bound the delay before a failed request is
	// tried again, doubling from one to the other.
	RetryInitial = 500 * time.Millisecond
	RetryMax     = 10 * time.Second
	// MinInterval floors the time between two scheduled actions on one
	// secret or token, so a tiny lease never spins.
	MinInterval = time.Second
	// ServiceAccountTokenFile is the Pod's projected service account
	// token, which the kubernetes method presents.
	ServiceAccountTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: a file path, not a credential
)

// Request headers.
const (
	headerToken   = "X-Vault-Token" //nolint:gosec // G101: a header name, not a credential
	headerRequest = "X-Vault-Request"
)

// Method is a RURALZ_VAULT_AUTH value.
type Method string

// Authentication methods.
const (
	// MethodKubernetes logs in with the Pod's service account token.
	MethodKubernetes Method = "kubernetes"
	// MethodAppRole logs in with a role ID and a secret ID.
	MethodAppRole Method = "approle"
	// MethodToken uses the token a Vault Agent sink writes.
	MethodToken Method = "token"
)

// Failures; their messages carry no token, response body or value.
var (
	// ErrRedirect is a redirect, which the client never follows.
	ErrRedirect = errors.New("vault answered with a redirect, which the Node never follows: point RURALZ_VAULT_ADDR at the active node or a load balancer")
	// ErrDeletedVersion is a KV version 2 secret whose current version is
	// deleted or destroyed.
	ErrDeletedVersion = errors.New("the secret's current version is deleted or destroyed")
	errMalformed      = errors.New("the response is not the JSON Vault documents")
	errTooLarge       = fmt.Errorf("the response exceeds %d bytes", MaxBodyBytes)
	errNoClientToken  = errors.New("the login answered no client token")
	errEmpty          = errors.New("the file is empty")
	errPath           = errors.New("the Vault path has an empty, . or .. segment")
	// errSystemPath is a path with a segment named after one of Vault's
	// own mounts, which hold the Node's token and Vault's configuration,
	// never a Bundle's secrets: auth/token/lookup-self, or
	// ns1/auth/token/lookup-self under a Vault Enterprise namespace, would
	// otherwise resolve the Node's own token.
	errSystemPath = errors.New("the Vault path has an auth, sys, identity or cubbyhole segment, naming Vault's own mounts, which no secretRef reads")
	// errNotAllowed is a path under no RURALZ_VAULT_ALLOWED_PREFIXES
	// prefix.
	errNotAllowed = errors.New("the Vault path lies under no RURALZ_VAULT_ALLOWED_PREFIXES prefix")
	errNoPrefixes = errors.New("RURALZ_VAULT_ALLOWED_PREFIXES names no prefix")
	errMethod     = errors.New("unknown RURALZ_VAULT_AUTH method")
)

// statusError is a Vault answer other than 2xx.
type statusError struct {
	what   string
	status int
}

func (e *statusError) Error() string {
	switch e.status {
	case http.StatusForbidden:
		return e.what + ": Vault refused the Node's token (403 permission denied)"
	case http.StatusNotFound:
		return e.what + ": Vault has nothing there (404)"
	default:
		return e.what + ": Vault answered " + strconv.Itoa(e.status) + " " + http.StatusText(e.status)
	}
}

// Config configures a Client.
type Config struct {
	// Addr is RURALZ_VAULT_ADDR, an https URL.
	Addr string
	// AllowedPrefixes are RURALZ_VAULT_ALLOWED_PREFIXES: the API path
	// prefixes a reference may read, each segment-aligned, at least one,
	// none with a system mount segment (CheckPrefix).
	AllowedPrefixes []string
	// Roots verifies Vault's certificate: RURALZ_VAULT_CA_FILE's bundle;
	// nil uses the system roots.
	Roots *x509.CertPool
	// Method is RURALZ_VAULT_AUTH.
	Method Method
	// AuthPath is RURALZ_VAULT_AUTH_PATH; "" is the method's name.
	AuthPath string
	// Role is RURALZ_VAULT_ROLE (kubernetes).
	Role string
	// RoleIDFile and SecretIDFile are RURALZ_VAULT_ROLE_ID_FILE and
	// RURALZ_VAULT_SECRET_ID_FILE (approle).
	RoleIDFile, SecretIDFile string
	// TokenFile is RURALZ_VAULT_TOKEN_FILE (token).
	TokenFile string
	// ServiceAccountTokenFile replaces ServiceAccountTokenFile (tests).
	ServiceAccountTokenFile string
	// Clock drives lifetimes and retries; nil selects clock.Real().
	Clock clock.Clock
	// Logger receives renewal failures; nil discards them.
	Logger *slog.Logger
}

// Client is the Node's Vault client; it implements secret.Remote. It is
// safe for concurrent use.
type Client struct {
	base       string // Addr without a trailing slash
	hc         *http.Client
	method     Method
	authPath   string
	role       string
	roleIDFile string
	secretFile string
	tokenFile  string
	saFile     string
	clock      clock.Clock
	log        *slog.Logger
	// prefixes are the allowed path prefixes, each split in segments.
	prefixes [][]string

	mu   sync.Mutex
	tok  *token
	ends map[uint64]tokenEnd // final ends of superseded tokens, by generation
	gen  uint64
}

var _ secret.Remote = (*Client)(nil)

// New returns a Client of cfg; it makes no request. An Addr that is not an
// https URL with a host, or an unknown Method, is an error.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Addr)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("vault: RURALZ_VAULT_ADDR %q is not an https URL with a host", cfg.Addr)
	}
	switch cfg.Method {
	case MethodKubernetes, MethodAppRole, MethodToken:
	default:
		return nil, fmt.Errorf("vault: %w %q", errMethod, cfg.Method)
	}
	if len(cfg.AllowedPrefixes) == 0 {
		return nil, fmt.Errorf("vault: %w", errNoPrefixes)
	}
	var prefixes [][]string
	for _, p := range cfg.AllowedPrefixes {
		segs, err := CheckPrefix(p)
		if err != nil {
			return nil, fmt.Errorf("vault: RURALZ_VAULT_ALLOWED_PREFIXES %q: %w", p, err)
		}
		prefixes = append(prefixes, segs)
	}
	c := &Client{
		base:       strings.TrimRight(cfg.Addr, "/"),
		method:     cfg.Method,
		authPath:   strings.Trim(cfg.AuthPath, "/"),
		role:       cfg.Role,
		roleIDFile: cfg.RoleIDFile,
		secretFile: cfg.SecretIDFile,
		tokenFile:  cfg.TokenFile,
		saFile:     cfg.ServiceAccountTokenFile,
		prefixes:   prefixes,
		clock:      cfg.Clock,
		log:        cfg.Logger,
		ends:       map[uint64]tokenEnd{},
	}
	if c.authPath == "" {
		c.authPath = string(cfg.Method)
	}
	if c.saFile == "" {
		c.saFile = ServiceAccountTokenFile
	}
	if c.clock == nil {
		c.clock = clock.Real()
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	tr := &http.Transport{
		TLSClientConfig:     tlsconf.Client(cfg.Roots),
		TLSHandshakeTimeout: RequestTimeout,
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
	}
	c.hc = &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// token is the Node's Vault token.
type token struct {
	value string
	// gen numbers the tokens the client held; a lease records the one
	// that read it.
	gen uint64
	// renewable and extendable: the token may be renewed, and the last
	// renewal granted what it asked; both false for the token method,
	// whose agent renews it.
	renewable, extendable bool
	// ttl is the TTL last granted at granted; zero never expires.
	ttl     time.Duration
	granted time.Time
}

// expires returns when t ends; zero when it never does.
func (t *token) expires() time.Time {
	if t.ttl <= 0 {
		return time.Time{}
	}
	return t.granted.Add(t.ttl)
}

// tokenEnd is when a token ends, which no renewal moves any more, and when
// that became known.
type tokenEnd struct {
	at, known time.Time
}

// envelope is the part of a Vault response the client reads.
type envelope struct {
	LeaseID       string                     `json:"lease_id"`
	Renewable     bool                       `json:"renewable"`
	LeaseDuration int64                      `json:"lease_duration"`
	Data          map[string]json.RawMessage `json:"data"`
	Auth          *struct {
		ClientToken   string `json:"client_token"`
		LeaseDuration int64  `json:"lease_duration"`
		Renewable     bool   `json:"renewable"`
	} `json:"auth"`
}

// seconds returns n seconds as a duration, clamped at zero.
func seconds(n int64) time.Duration {
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// do sends one request within RequestTimeout and decodes a 2xx answer;
// what names the request in errors. tok, when not "", is sent as
// X-Vault-Token. An answer that comes once the request has ended is none:
// a server that sees its client leave may answer with an empty 200, which
// would read as a secret without values or a token that never expires.
func (c *Client) do(ctx context.Context, method, path, tok string, body any, what string) (*envelope, error) {
	rctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(rctx, method, c.base+"/v1/"+path, rd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	req.Header.Set(headerRequest, "true")
	if tok != "" {
		req.Header.Set(headerToken, tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	unanswered := func(err error) error {
		if ctx.Err() == nil && rctx.Err() != nil {
			return fmt.Errorf("%s: the request timed out", what)
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, unanswered(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	defer clear(raw)
	if err == nil {
		err = rctx.Err()
	}
	if err != nil {
		return nil, unanswered(err)
	}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, fmt.Errorf("%s: %w", what, ErrRedirect)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, &statusError{what: what, status: resp.StatusCode}
	case len(raw) > MaxBodyBytes:
		return nil, fmt.Errorf("%s: %w", what, errTooLarge)
	}
	var env envelope
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("%s: %w", what, errMalformed)
		}
	}
	return &env, nil
}

// readFile returns the trimmed content of a credential file.
func readFile(name, setting string) (string, error) {
	b, err := os.ReadFile(name) //nolint:gosec // G304: a file a RURALZ_VAULT_* setting or the service account names
	if err != nil {
		return "", fmt.Errorf("%s: %w", setting, err)
	}
	defer clear(b)
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s %s: %w", setting, name, errEmpty)
	}
	return v, nil
}

// segments splits a Vault path, trimmed of slashes, into its segments:
// none empty, . or .., and none named after one of Vault's own mounts,
// wherever a namespace prefix puts it.
func segments(name string) ([]string, error) {
	segs := strings.Split(strings.Trim(name, "/"), "/")
	for _, s := range segs {
		switch s {
		case "", ".", "..":
			return nil, errPath
		case "auth", "sys", "identity", "cubbyhole":
			return nil, errSystemPath
		}
	}
	return segs, nil
}

// CheckPrefix returns the segments of a RURALZ_VAULT_ALLOWED_PREFIXES
// entry: trimmed of slashes, no segment empty, . or .., and none named
// auth, sys, identity or cubbyhole, so no prefix lets a reference reach
// Vault's own mounts.
func CheckPrefix(p string) ([]string, error) { return segments(p) }

// apiPath returns the URL path of a Vault API path, each segment escaped,
// when it lies under an allowed prefix, segment-aligned, and has no
// system mount segment, so no secretRef reads the Node's token or Vault's
// configuration (docs/architecture/08-security-and-identity.md "Secrets"
// rule 5).
func (c *Client) apiPath(name string) (string, error) {
	segs, err := segments(name)
	if err != nil {
		return "", err
	}
	allowed := false
	for _, p := range c.prefixes {
		if len(p) <= len(segs) && slices.Equal(p, segs[:len(p)]) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", errNotAllowed
	}
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = url.PathEscape(s)
	}
	return strings.Join(out, "/"), nil
}

// current returns the token to send, logging in, renewing it or reading
// the token file as due (package documentation "Authentication"); force
// logs in again, or looks the token file's token up again, whatever the
// token's lifetime.
func (c *Client) current(ctx context.Context, force bool) (*token, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	if c.method == MethodToken {
		return c.tokenFileLocked(ctx, force, now)
	}
	t := c.tok
	switch {
	case force || t == nil:
		return c.loginLocked(ctx, now)
	case !t.expires().IsZero() && !now.Before(t.expires()):
		return c.loginLocked(ctx, now)
	case t.ttl > 0 && !now.Before(t.granted.Add(t.ttl-t.ttl/3)):
		if t.renewable && t.extendable {
			err := c.renewSelfLocked(ctx, t, now)
			if err == nil {
				return t, nil
			}
			c.log.WarnContext(ctx, "vault token renewal failed", slog.String(catalog.KeyError, err.Error()))
		}
		return c.loginLocked(ctx, now)
	default:
		return t, nil
	}
}

// loginLocked logs in by the client's method and makes the new token
// current; the old one's end becomes final.
func (c *Client) loginLocked(ctx context.Context, now time.Time) (*token, error) {
	what := "vault login at auth/" + c.authPath
	var body map[string]string
	switch c.method {
	case MethodKubernetes:
		jwt, err := readFile(c.saFile, "the service account token")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		body = map[string]string{"role": c.role, "jwt": jwt}
	case MethodAppRole:
		roleID, err := readFile(c.roleIDFile, "RURALZ_VAULT_ROLE_ID_FILE")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		secretID, err := readFile(c.secretFile, "RURALZ_VAULT_SECRET_ID_FILE")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		body = map[string]string{"role_id": roleID, "secret_id": secretID}
	default:
		return nil, fmt.Errorf("%s: %w", what, errMethod)
	}
	env, err := c.do(ctx, http.MethodPost, "auth/"+c.authPath+"/login", "", body, what)
	clear(body)
	if err != nil {
		return nil, err
	}
	if env.Auth == nil || env.Auth.ClientToken == "" {
		return nil, fmt.Errorf("%s: %w", what, errNoClientToken)
	}
	c.gen++
	t := &token{
		value: env.Auth.ClientToken, gen: c.gen,
		renewable: env.Auth.Renewable, extendable: true,
		ttl: seconds(env.Auth.LeaseDuration), granted: now,
	}
	c.supersedeLocked(t, now)
	return t, nil
}

// renewSelfLocked renews t for its TTL again; a grant shorter than asked
// means the token reached its maximum TTL and is no longer extendable.
func (c *Client) renewSelfLocked(ctx context.Context, t *token, now time.Time) error {
	asked := t.ttl
	env, err := c.do(ctx, http.MethodPost, "auth/token/renew-self", t.value,
		map[string]int64{"increment": int64(asked / time.Second)}, "vault token renewal")
	if err != nil {
		return err
	}
	if env.Auth == nil {
		return fmt.Errorf("vault token renewal: %w", errMalformed)
	}
	t.ttl, t.granted = seconds(env.Auth.LeaseDuration), now
	t.renewable = env.Auth.Renewable
	t.extendable = t.ttl >= asked
	return nil
}

// tokenFileLocked returns the token the agent's sink file holds, looking a
// new one up for its TTL; the token it replaces is looked up once more for
// the time it has left, which becomes its final end.
func (c *Client) tokenFileLocked(ctx context.Context, force bool, now time.Time) (*token, error) {
	v, err := readFile(c.tokenFile, "RURALZ_VAULT_TOKEN_FILE")
	if err != nil {
		return nil, fmt.Errorf("vault token: %w", err)
	}
	old := c.tok
	if old != nil && old.value == v {
		if !force {
			return old, nil
		}
		ttl, err := c.lookupSelf(ctx, v)
		if err != nil {
			return nil, err
		}
		old.ttl, old.granted = ttl, now
		return old, nil
	}
	ttl, err := c.lookupSelf(ctx, v)
	if err != nil {
		return nil, err
	}
	if old != nil {
		// The agent replaced the token: the old one lives as long as Vault
		// still says, or never when it never expires, and the leases it
		// read are read again before it ends; one Vault no longer knows
		// has ended.
		left, err := c.lookupSelf(ctx, old.value)
		switch {
		case err != nil:
			old.ttl = time.Nanosecond
		default:
			old.ttl = left
		}
		old.granted = now
	}
	c.gen++
	t := &token{value: v, gen: c.gen, ttl: ttl, granted: now}
	c.supersedeLocked(t, now)
	return t, nil
}

// lookupSelf returns the TTL Vault reports for tok; zero never expires.
func (c *Client) lookupSelf(ctx context.Context, tok string) (time.Duration, error) {
	env, err := c.do(ctx, http.MethodGet, "auth/token/lookup-self", tok, nil, "vault token lookup")
	if err != nil {
		return 0, err
	}
	var ttl int64
	if raw, ok := env.Data["ttl"]; ok {
		if json.Unmarshal(raw, &ttl) != nil {
			return 0, fmt.Errorf("vault token lookup: %w", errMalformed)
		}
	}
	return seconds(ttl), nil
}

// supersedeLocked makes t current; the token it replaces ends, finally,
// when it expires, or never for a token that never expires.
func (c *Client) supersedeLocked(t *token, now time.Time) {
	if old := c.tok; old != nil {
		if end := old.expires(); !end.IsZero() {
			c.ends[old.gen] = tokenEnd{at: end, known: now}
		}
		// Keep the ends of the last eight tokens: older leases have been
		// read again long since.
		for g := range c.ends {
			if g+8 < t.gen {
				delete(c.ends, g)
			}
		}
	}
	c.tok = t
}

// finalEnd returns when the token of generation gen ends for good and when
// that became known; ok false while it can still be extended.
func (c *Client) finalEnd(gen uint64) (tokenEnd, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.ends[gen]; ok {
		return e, true
	}
	t := c.tok
	if t == nil || t.gen != gen || t.expires().IsZero() {
		return tokenEnd{}, false
	}
	if c.method != MethodToken && (!t.renewable || !t.extendable) {
		return tokenEnd{at: t.expires(), known: t.granted}, true
	}
	return tokenEnd{}, false
}

// tokenDue returns when the current login token is next renewed or
// replaced; zero for none (the token method, or no token yet).
func (c *Client) tokenDue() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.tok
	if c.method == MethodToken || t == nil || t.ttl <= 0 {
		return time.Time{}
	}
	return t.granted.Add(max(t.ttl-t.ttl/3, MinInterval))
}
