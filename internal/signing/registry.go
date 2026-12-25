// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// Registry bounds (target values of docs/adr/0017-artifact-signing.md
// "Bounds" and docs/architecture/04-control-plane-and-gitops.md "Building
// and recording a Revision").
const (
	// MaxArtifactBytes bounds one fetched artifact: a Revision layer or a
	// Plugin artifact.
	MaxArtifactBytes = 64 << 20
	// FetchTimeout bounds one fetch, its signature check included.
	FetchTimeout = 30 * time.Second
	// MaxManifestBytes bounds a manifest, a tags list page and a referrers
	// page: the OCI client's metadata bound.
	MaxManifestBytes = 4 << 20
	// maxRedirects bounds the redirects one request follows.
	maxRedirects = 10
	// maxListPages bounds the pages of one tags or referrers listing, so a
	// registry cannot page without end.
	maxListPages = 64
	// dialTimeout and headerTimeout bound one connect and the wait for a
	// response's headers: socket deadlines the Go runtime enforces.
	dialTimeout   = 10 * time.Second
	headerTimeout = 30 * time.Second
	// maxResponseHeaderBytes caps a response's header block.
	maxResponseHeaderBytes = 64 << 10
)

// Media types of OCI content.
const (
	// MediaTypeImageManifest is the OCI image manifest.
	MediaTypeImageManifest = ocispec.MediaTypeImageManifest
	// MediaTypeEmpty is the OCI empty descriptor's media type: the config
	// of an artifact that has none.
	MediaTypeEmpty = ocispec.MediaTypeEmptyJSON
)

// Errors of registry calls; each also carries the registry's answer.
var (
	// ErrNotFound reports a repository, tag, manifest or blob the registry
	// does not hold.
	ErrNotFound = errors.New("signing: the registry holds no such repository, tag, manifest or blob")
	// ErrDenied reports a registry that refused the request's credentials,
	// or answered 401 or 403 to an anonymous one.
	ErrDenied = errors.New("signing: the registry refused the credentials")
	// ErrUnavailable reports a registry that could not answer: a network
	// or TLS failure, a 5xx or 429 answer, a timeout. A caller retries.
	ErrUnavailable = errors.New("signing: the registry is unavailable")
	// ErrInvalidManifest reports a manifest that does not decode as the
	// media type it was served as.
	ErrInvalidManifest = errors.New("signing: not a valid manifest")
	// ErrTimeout reports a call that ran past its deadline: transient.
	ErrTimeout = errors.New("signing: deadline passed")
	// ErrRedirect reports a redirect to a host RegistryOptions.AllowRedirect
	// does not admit: it was not followed.
	ErrRedirect = errors.New("signing: the registry answered with a redirect that is not followed")
	// ErrHostRefused reports a request to a host RegistryOptions.AllowHost
	// does not admit, such as a token service: it was not sent.
	ErrHostRefused = errors.New("signing: the host is not allowed")
	// errStopListing ends a listing once it has what it needs.
	errStopListing = errors.New("signing: listing complete")
)

// Descriptor is an OCI content descriptor with a sha256 digest.
type Descriptor struct {
	// MediaType is the content's media type.
	MediaType string
	// Digest is the content's sha256 digest.
	Digest revision.Digest
	// Size is the content's length in bytes.
	Size int64
	// ArtifactType is the artifact type of a manifest, when it has one.
	ArtifactType string
	// Annotations are the descriptor's annotations.
	Annotations map[string]string
}

// oci converts d to the OCI type.
func (d Descriptor) oci() ocispec.Descriptor {
	return ocispec.Descriptor{
		MediaType: d.MediaType, Digest: digest.Digest(d.Digest.String()), Size: d.Size,
		ArtifactType: d.ArtifactType, Annotations: d.Annotations,
	}
}

// fromOCI converts an OCI descriptor, refusing every digest but a full
// sha256.
func fromOCI(d ocispec.Descriptor) (Descriptor, error) {
	dg, err := ParseDigest(d.Digest.String())
	if err != nil {
		return Descriptor{}, fmt.Errorf("signing: descriptor digest: %w", err)
	}
	if d.Size < 0 {
		return Descriptor{}, fmt.Errorf("signing: descriptor size %d", d.Size)
	}
	return Descriptor{MediaType: d.MediaType, Digest: dg, Size: d.Size, ArtifactType: d.ArtifactType, Annotations: d.Annotations}, nil
}

// RegistryOptions configure a Repository.
type RegistryOptions struct {
	// Credentials resolve the credential each registry host gets; nil is
	// anonymous.
	Credentials *Credentials
	// RootCAs verify registry certificates; nil uses the system roots
	// (which SSL_CERT_FILE and SSL_CERT_DIR extend on Linux and replace on
	// macOS and Windows).
	RootCAs *x509.CertPool
	// Proxy picks a proxy per request; nil connects directly.
	Proxy func(*http.Request) (*url.URL, error)
	// DialContext dials connections, such as an egress guard's dialer;
	// nil uses a net.Dialer with a 10 s connect timeout.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	// AllowRedirect, when set, admits the host and port of each redirect a
	// registry answers with, and says why it refuses one, which is then
	// ErrRedirect; nil follows every redirect. A host it admits serves
	// redirects alone: AllowHost decides on every other request to it.
	AllowRedirect func(hostport string) error
	// AllowHost, when set, admits each host and port other than the
	// repository's registry a request goes to, such as the token service a
	// registry's challenge names. A request to any other host is refused
	// before it is sent, with ErrHostRefused. It does not apply to a
	// redirect.
	AllowHost func(hostport string) bool
	// Transport, when set, carries every request instead of a transport
	// NewRepository builds: a registry that knows its client by the
	// certificate of the connection, as Ruralz Control's Plugin pull relay
	// knows a Node. Credentials, RootCAs, Proxy, DialContext, AllowRedirect
	// and AllowHost do not apply then: no credential is looked up, no token
	// service is asked and no redirect is followed, so nothing leaves that
	// connection.
	Transport http.RoundTripper
	// UserAgent is sent with every request; empty sends Go's default.
	UserAgent string
	// Clock arms the deadlines of the calls that take a timeout; nil
	// means clock.Real().
	Clock clock.Clock
}

// Repository is one OCI repository of one registry, reached over TLS 1.2
// or newer with the server certificate verified; there is no cleartext
// registry connection. A credential is sent only to its registry host:
// the client drops Authorization once a redirect leaves the registry's
// origin, follows at most 10 redirects, only to the hosts AllowRedirect
// admits, and never from https to http. An error names the host a request
// went to and leaves the query of its address out, which can carry the
// signature that opens a blob store. Repository is safe for concurrent use.
type Repository struct {
	ref    Reference
	client remote.Client
	repo   *remote.Repository
	clk    clock.Clock
}

// NewRepository returns the repository ref names; ref's tag and digest
// are ignored.
func NewRepository(ref Reference, o RegistryOptions) (*Repository, error) {
	if err := CheckRegistry(ref.Registry); err != nil {
		return nil, err
	}
	if err := checkRepository(ref.Repository); err != nil {
		return nil, err
	}
	ociRef := registry.Reference{Registry: ref.Registry, Repository: ref.Repository}
	client := registryClient(ociRef.Host(), o)
	clk := o.Clock
	if clk == nil {
		clk = clock.Real()
	}
	return &Repository{
		ref:    Reference{Registry: ref.Registry, Repository: ref.Repository},
		client: client,
		repo: &remote.Repository{
			Client:               client,
			Reference:            ociRef,
			MaxMetadataBytes:     MaxManifestBytes,
			SkipReferrersGC:      true,
			TagListMaxPages:      maxListPages,
			ReferrerListMaxPages: maxListPages,
		},
		clk: clk,
	}, nil
}

// registryClient returns the client of the requests to a repository on
// host: one that answers a registry's challenge with the credential of its
// host, or, over o.Transport, one that has nothing to answer with.
func registryClient(host string, o RegistryOptions) remote.Client {
	if o.Transport != nil {
		return &certificateClient{
			c: &http.Client{
				Transport:     o.Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			},
			userAgent: o.UserAgent,
		}
	}
	dial := o.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	transport := &http.Transport{
		Proxy:       o.Proxy,
		DialContext: dial,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    o.RootCAs,
		},
		TLSHandshakeTimeout:    dialTimeout,
		ResponseHeaderTimeout:  headerTimeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		ForceAttemptHTTP2:      true,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        90 * time.Second,
	}
	httpClient := &http.Client{Transport: transport, CheckRedirect: checkRedirect(o.AllowRedirect)}
	if o.AllowHost != nil {
		httpClient.Transport = &hostGuard{next: transport, registry: host, allow: o.AllowHost}
	}
	creds := o.Credentials
	client := &auth.Client{
		Client: httpClient,
		Cache:  auth.NewCache(),
		Credential: func(ctx context.Context, hostport string) (auth.Credential, error) {
			c, err := creds.Lookup(ctx, hostport)
			if err != nil {
				return auth.EmptyCredential, err
			}
			return auth.Credential{
				Username: c.Username, Password: c.Password,
				RefreshToken: c.IdentityToken, AccessToken: c.RegistryToken,
			}, nil
		},
	}
	if o.UserAgent != "" {
		client.SetUserAgent(o.UserAgent)
	}
	return client
}

// certificateClient sends the requests of a repository reached over
// RegistryOptions.Transport.
type certificateClient struct {
	c         *http.Client
	userAgent string
}

// Do implements remote.Client: it sends req with the user agent and
// returns whatever the registry answers.
func (c *certificateClient) Do(req *http.Request) (*http.Response, error) {
	if c.userAgent != "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", c.userAgent)
	}
	return c.c.Do(req)
}

// checkRedirect follows at most maxRedirects redirects, never one from
// https to http, and only to a host allow admits, any when it is nil; the
// auth client drops credentials once a redirect leaves the registry's
// origin.
func checkRedirect(allow func(hostport string) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("signing: stopped after %d redirects", maxRedirects)
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("signing: refusing a redirect to %s, which is not https", req.URL.Host)
		}
		if allow == nil {
			return nil
		}
		if err := allow(req.URL.Host); err != nil {
			return fmt.Errorf("%w: to %s: %w", ErrRedirect, req.URL.Host, err)
		}
		return nil
	}
}

// hostGuard refuses, before it is sent, a request to a host that is
// neither the repository's registry nor admitted by allow. A redirect
// passed checkRedirect already.
type hostGuard struct {
	next     http.RoundTripper
	registry string
	allow    func(hostport string) bool
}

// RoundTrip implements http.RoundTripper.
func (g *hostGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	redirected := req.Response != nil // which net/http sets then
	if host := req.URL.Host; !redirected && !strings.EqualFold(host, g.registry) && !g.allow(host) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: %s", ErrHostRefused, host)
	}
	return g.next.RoundTrip(req)
}

// Reference returns the repository's registry and repository.
func (r *Repository) Reference() Reference { return r.ref }

// Resolve returns the descriptor of the manifest tag names.
func (r *Repository) Resolve(ctx context.Context, tag string) (Descriptor, error) {
	if err := checkTag(tag); err != nil {
		return Descriptor{}, err
	}
	d, err := r.repo.Resolve(ctx, tag)
	if err != nil {
		return Descriptor{}, r.classify("resolve "+r.ref.Name()+":"+tag, err)
	}
	out, err := fromOCI(d)
	if err != nil {
		return Descriptor{}, fmt.Errorf("%w: resolve %s:%s: %w", ErrInvalidManifest, r.ref.Name(), tag, err)
	}
	return out, nil
}

// manifestAccept is the Accept header of a manifest fetched by digest
// whose media type the caller does not know.
const manifestAccept = ocispec.MediaTypeImageManifest + ", " + ocispec.MediaTypeImageIndex + ", " +
	"application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"

// FetchManifest fetches the manifest d names by digest and returns its
// bytes, which hash to d.Digest (ErrMismatch otherwise) and hold at most
// MaxManifestBytes (ErrTooLarge).
func (r *Repository) FetchManifest(ctx context.Context, d Descriptor) ([]byte, error) {
	accept := d.MediaType
	if accept == "" {
		accept = manifestAccept
	}
	return r.fetch(ctx, "manifests", d, accept, MaxManifestBytes)
}

// FetchBlob fetches the blob d names by digest: at most limit bytes
// (ErrTooLarge, before any byte when d.Size or the response's length
// already says so), hashing to d.Digest (ErrMismatch).
func (r *Repository) FetchBlob(ctx context.Context, d Descriptor, limit int64) ([]byte, error) {
	return r.fetch(ctx, "blobs", d, "", limit)
}

// WriteBlob is FetchBlob that writes the blob to w as it arrives instead of
// holding it in memory. The digest is known only once w has every byte, so
// w's content counts only when WriteBlob returns nil; an error of w's is
// ErrSink.
func (r *Repository) WriteBlob(ctx context.Context, d Descriptor, limit int64, w io.Writer) error {
	return r.copyTo(ctx, "blobs", d, "", limit, w)
}

// fetch is copyTo into memory.
func (r *Repository) fetch(ctx context.Context, kind string, d Descriptor, accept string, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	if err := r.copyTo(ctx, kind, d, accept, limit, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// copyTo GETs /v2/<repository>/<kind>/<digest> through the auth client,
// which follows redirects such as a blob store's, and copies the body to w
// through SHA-256 within limit.
func (r *Repository) copyTo(ctx context.Context, kind string, d Descriptor, accept string, limit int64, w io.Writer) error {
	if limit <= 0 {
		return ErrLimit
	}
	what := kind[:len(kind)-1] + " " + d.Digest.Short()
	if d.Digest.IsZero() {
		return fmt.Errorf("%w: %s", ErrNoDigest, kind)
	}
	if d.Size > limit {
		return fmt.Errorf("%w: %s holds %d bytes, more than %d", ErrTooLarge, what, d.Size, limit)
	}
	ref := r.repo.Reference
	ref.Reference = d.Digest.String()
	ctx = auth.AppendRepositoryScope(ctx, ref, auth.ActionPull)
	u := (&url.URL{Scheme: "https", Host: ref.Host(), Path: "/v2/" + ref.Repository + "/" + kind + "/" + d.Digest.String()}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("signing: fetch %s: %w", what, err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return r.classify("fetch "+what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError(resp, "fetch "+what); err != nil {
		return err
	}
	if resp.ContentLength > limit {
		return fmt.Errorf("%w: %s is %d bytes long, more than %d", ErrTooLarge, what, resp.ContentLength, limit)
	}
	n := &counter{w: w}
	if err := streamPlain(ctx, resp.Body, d.Digest, limit, n); err != nil {
		switch {
		case errors.Is(err, ErrMismatch), errors.Is(err, ErrTooLarge), errors.Is(err, ErrSink):
			return fmt.Errorf("%w: %s", err, what)
		case ctx.Err() != nil:
			return fmt.Errorf("signing: fetch %s: %w", what, ctx.Err())
		default:
			return fmt.Errorf("%w: fetch %s: %w", ErrUnavailable, what, err)
		}
	}
	if d.Size > 0 && n.bytes != d.Size {
		return fmt.Errorf("%w: %s holds %d bytes, its descriptor says %d", ErrMismatch, what, n.bytes, d.Size)
	}
	return nil
}

// counter counts the bytes w took.
type counter struct {
	w     io.Writer
	bytes int64
}

// Write writes to w.
func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.bytes += int64(n)
	return n, err
}

// Bounds of the reason a registry's error answer gives: the part of its
// body that is read, and the part of the message that is kept.
const (
	maxErrorBody    = 16 << 10
	maxErrorMessage = 256
)

// Codes of the OCI error format by which a registry that checks what it
// serves, such as Ruralz Control's Plugin pull relay, reports content that
// is not what its digest names or is past its limit.
const (
	registryDigestInvalid = "DIGEST_INVALID"
	registrySizeInvalid   = "SIZE_INVALID"
)

// statusError maps a response that is not 200 to ErrMismatch or
// ErrTooLarge when its OCI error code says so, else by its status to
// ErrNotFound, ErrDenied, ErrUnavailable or a plain error, naming op and
// the code and message of the answer's first OCI error.
func statusError(resp *http.Response, op string) error {
	status := resp.StatusCode
	if status == http.StatusOK {
		return nil
	}
	code, reason := errorReason(resp.Body)
	detail := fmt.Sprintf("%s: response status %d", op, status)
	if reason != "" {
		detail += ": " + reason
	}
	switch {
	case code == registryDigestInvalid:
		return fmt.Errorf("%w: %s", ErrMismatch, detail)
	case code == registrySizeInvalid:
		return fmt.Errorf("%w: %s", ErrTooLarge, detail)
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, detail)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w: %s", ErrDenied, detail)
	case status == http.StatusTooManyRequests || status >= 500:
		return fmt.Errorf("%w: %s", ErrUnavailable, detail)
	default:
		return fmt.Errorf("signing: %s", detail)
	}
}

// errorReason reads the first error of an OCI error answer: its code, and
// "CODE: message" with everything but printable ASCII dropped; empty for a
// body of any other form.
func errorReason(body io.Reader) (code, reason string) {
	b, err := io.ReadAll(io.LimitReader(body, maxErrorBody))
	if err != nil {
		return "", ""
	}
	var answer struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(b, &answer) != nil || len(answer.Errors) == 0 {
		return "", ""
	}
	printable := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r < ' ' || r > '~' {
				return -1
			}
			return r
		}, s)
		return strings.TrimSpace(s[:min(len(s), maxErrorMessage)])
	}
	code = printable(answer.Errors[0].Code)
	reason = code
	if m := printable(answer.Errors[0].Message); m != "" && code != "" {
		reason += ": " + m
	} else {
		reason += m
	}
	return code, reason
}

// Referrers returns up to limit descriptors of the manifests whose
// subject is subject and whose artifact type is artifactType, in the
// registry's order, through the referrers API or, where the registry has
// none, the referrers tag schema. It stops listing once it has limit.
func (r *Repository) Referrers(ctx context.Context, subject Descriptor, artifactType string, limit int) ([]Descriptor, error) {
	if limit <= 0 {
		return nil, ErrLimit
	}
	var out []Descriptor
	err := r.repo.Referrers(ctx, subject.oci(), artifactType, func(page []ocispec.Descriptor) error {
		for _, d := range page {
			if artifactType != "" && d.ArtifactType != artifactType {
				continue
			}
			desc, err := fromOCI(d)
			if err != nil {
				// A referrer without a full sha256 digest is skipped, never
				// tried.
				continue
			}
			out = append(out, desc)
			if len(out) == limit {
				return errStopListing
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopListing) {
		return nil, r.classify("list referrers of "+subject.Digest.Short(), err)
	}
	return out, nil
}

// Tags returns the repository's tags in the registry's order, at most
// limit (ErrTooLarge past it).
func (r *Repository) Tags(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, ErrLimit
	}
	var out []string
	err := r.repo.Tags(ctx, "", func(page []string) error {
		if len(out)+len(page) > limit {
			return fmt.Errorf("%w: more than %d tags", ErrTooLarge, limit)
		}
		out = append(out, page...)
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		return nil, r.classify("list tags of "+r.ref.Name(), err)
	}
	return out, nil
}

// PushBlob uploads content as a blob of mediaType and returns its
// descriptor; a blob the registry already holds is not sent again.
func (r *Repository) PushBlob(ctx context.Context, mediaType string, content []byte) (Descriptor, error) {
	d := Descriptor{MediaType: mediaType, Digest: revision.Sum(content), Size: int64(len(content))}
	exists, err := r.repo.Blobs().Exists(ctx, d.oci())
	if err != nil {
		return Descriptor{}, r.classify("check blob "+d.Digest.Short(), err)
	}
	if exists {
		return d, nil
	}
	if err := r.repo.Blobs().Push(ctx, d.oci(), bytes.NewReader(content)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return Descriptor{}, r.classify("push blob "+d.Digest.Short(), err)
	}
	return d, nil
}

// PushManifest uploads content as a manifest of mediaType, tagged tag
// unless tag is empty, and returns its descriptor. A manifest with a
// subject is listed among the subject's referrers, through the referrers
// tag schema where the registry has no referrers API.
func (r *Repository) PushManifest(ctx context.Context, mediaType string, content []byte, tag string) (Descriptor, error) {
	if int64(len(content)) > MaxManifestBytes {
		return Descriptor{}, fmt.Errorf("%w: manifest of %d bytes, more than %d", ErrTooLarge, len(content), MaxManifestBytes)
	}
	d := Descriptor{MediaType: mediaType, Digest: revision.Sum(content), Size: int64(len(content))}
	var err error
	if tag == "" {
		err = r.repo.Manifests().Push(ctx, d.oci(), bytes.NewReader(content))
	} else {
		if terr := checkTag(tag); terr != nil {
			return Descriptor{}, terr
		}
		err = r.repo.Manifests().PushReference(ctx, d.oci(), bytes.NewReader(content), tag)
	}
	if err != nil {
		return Descriptor{}, r.classify("push manifest "+d.Digest.Short(), err)
	}
	return d, nil
}

// classify wraps a registry error in ErrNotFound, ErrDenied or
// ErrUnavailable; the context's own errors, a refused redirect and a
// refused host pass unwrapped.
func (r *Repository) classify(op string, err error) error {
	if err == nil {
		return nil
	}
	err = withoutQuery(err)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("signing: %s: %w", op, err)
	}
	var resp *errcode.ErrorResponse
	var ue *url.Error
	switch {
	case errors.Is(err, ErrRedirect), errors.Is(err, ErrHostRefused):
		// The URL error around the refusal holds the whole address.
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("signing: %s: %w", op, err)
	case errors.As(err, &resp):
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w: %s: %w", ErrNotFound, op, err)
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return fmt.Errorf("%w: %s: %w", ErrDenied, op, err)
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			return fmt.Errorf("%w: %s: %w", ErrUnavailable, op, err)
		default:
			return fmt.Errorf("signing: %s: %w", op, err)
		}
	case errors.Is(err, auth.ErrBasicCredentialNotFound):
		return fmt.Errorf("%w: %s: the registry asks for credentials and none are configured for %s", ErrDenied, op, r.ref.Registry)
	case errors.Is(err, errdef.ErrNotFound):
		return fmt.Errorf("%w: %s: %w", ErrNotFound, op, err)
	case errors.Is(err, errdef.ErrSizeExceedsLimit):
		return fmt.Errorf("%w: %s: %w", ErrTooLarge, op, err)
	case errors.Is(err, ErrCredentialHelper):
		return fmt.Errorf("signing: %s: %w", op, err)
	default:
		return fmt.Errorf("%w: %s: %w", ErrUnavailable, op, err)
	}
}

// queryless is an error whose text leaves out the query of the address its
// request went to.
type queryless struct {
	err  error
	text string
}

func (e *queryless) Error() string { return e.text }

func (e *queryless) Unwrap() error { return e.err }

// withoutQuery returns err without the query of the address it names: a
// blob store's, to which a registry redirected the request, can carry the
// signature that grants access to it.
func withoutQuery(err error) error {
	text := err.Error()
	cut := func(address string) {
		if path, query, ok := strings.Cut(address, "?"); ok && query != "" {
			text = strings.ReplaceAll(text, address, path)
		}
	}
	var failed *url.Error
	if errors.As(err, &failed) {
		cut(failed.URL)
	}
	var answered *errcode.ErrorResponse
	if errors.As(err, &answered) && answered.URL != nil {
		cut(answered.URL.String())
	}
	if text == err.Error() {
		return err
	}
	return &queryless{err: err, text: text}
}

// Within runs fn under a deadline of d on the repository's clock; the
// context's cause is ErrTimeout once it passes.
func (r *Repository) Within(ctx context.Context, d time.Duration, fn func(ctx context.Context) error) error {
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := r.clk.AfterFunc(d, func() { cancel(ErrTimeout) })
	defer t.Stop()
	err := fn(cctx)
	if cause := context.Cause(cctx); errors.Is(cause, ErrTimeout) && ctx.Err() == nil {
		return fmt.Errorf("%w after %v: %w", ErrTimeout, d, err)
	}
	return err
}
