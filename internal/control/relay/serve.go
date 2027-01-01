// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Header fields of the API.
const (
	headerVersion = "Docker-Distribution-API-Version"
	apiVersion    = "registry/2.0"
	headerDigest  = "Docker-Content-Digest"
	// headerFilters names the filters a referrers answer applied.
	headerFilters = "OCI-Filters-Applied"
	// queryArtifactType is the referrers filter, a query parameter.
	queryArtifactType = "artifactType"
)

// Codes of the OCI error format.
const (
	codeUnauthorized    = "UNAUTHORIZED"
	codeDenied          = "DENIED"
	codeUnsupported     = "UNSUPPORTED"
	codeUnavailable     = "UNAVAILABLE"
	codeNameUnknown     = "NAME_UNKNOWN"
	codeManifestUnknown = "MANIFEST_UNKNOWN"
	codeBlobUnknown     = "BLOB_UNKNOWN"
	codeDigestInvalid   = "DIGEST_INVALID"
	codeSizeInvalid     = "SIZE_INVALID"
)

// answer is a refused request's status and OCI error.
type answer struct {
	status        int
	code, message string
}

// ServeHTTP serves the API under Prefix: GET and HEAD of a manifest, a
// blob, or the signature referrers of an artifact, each by digest, for the
// artifacts the recorded Revisions of the asking Node's Environment name, and
// of the files they pin, each a blob of relayref.Pinned. The base path alone
// says whether the replica would keep a Control Stream of the Node now. Errors
// are in the OCI error format.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h := w.Header()
	h.Set(headerVersion, apiVersion)
	h.Set("X-Content-Type-Options", "nosniff")
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		refuse(w, answer{http.StatusMethodNotAllowed, codeUnsupported, "the relay is read-only"})
		return
	}
	repository, k, arg, ok := route(req.URL.Path)
	of, a := r.admit(req, repository)
	switch {
	case a != nil:
	case repository == "" && ok:
		if a = r.unready(); a == nil {
			h.Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
	case !ok:
		refuse(w, answer{http.StatusNotFound, codeUnsupported, "the relay serves manifests, blobs and referrers by digest"})
		return
	default:
		a = r.serve(w, req, of, k, arg)
	}
	status := http.StatusOK
	if a != nil {
		status = a.status
		refuse(w, *a)
	}
	if ok && repository != "" {
		r.met.served(k, status)
	}
}

// unready is the answer of a replica that would not keep a Control Stream now,
// nil for one that would.
func (r *Relay) unready() *answer {
	if r.o.Serving == nil {
		return nil
	}
	if err := r.o.Serving(); err != nil {
		return &answer{http.StatusServiceUnavailable, codeUnavailable, err.Error()}
	}
	return nil
}

// route splits a path into the repository, the kind of object and its
// digest or tag; the base path has none of them. The last two segments
// decide, as a repository may hold a component named blobs.
func route(path string) (repository string, k kind, arg string, ok bool) {
	rest, ok := strings.CutPrefix(path, Prefix)
	if !ok || rest == "" {
		return "", 0, "", ok
	}
	i := strings.LastIndexByte(rest, '/')
	if i < 0 {
		return "", 0, "", false
	}
	rest, arg = rest[:i], rest[i+1:]
	if i = strings.LastIndexByte(rest, '/'); i <= 0 || arg == "" {
		return "", 0, "", false
	}
	switch rest[i+1:] {
	case "manifests":
		k = kindManifest
	case "blobs":
		k = kindBlob
	case "referrers":
		k = kindReferrers
	default:
		return "", 0, "", false
	}
	return rest[:i], k, arg, true
}

// admit checks the request's Node certificate as a stream's is checked and
// returns what the Node's Environment is served under repository.
func (r *Relay) admit(req *http.Request, repository string) (offer, *answer) {
	peer, err := controlstream.PeerOf(req)
	if err != nil {
		return offer{}, &answer{http.StatusUnauthorized, codeUnauthorized, err.Error()}
	}
	var of offer
	var refused error
	err = r.o.Store.View(func(v controlstore.View) {
		var node fleet.Node
		if node, refused = r.o.Admit(v, peer); refused == nil {
			of = r.retained.under(v, node.Environment, repository)
		}
	})
	if err = errors.Join(err, refused); err == nil {
		return of, nil
	}
	// Only RZ-CP-003 refuses the Node. Anything else says that this replica, or this
	// regional relay, cannot judge it, so the pull is tried again, at another address
	// too.
	if code, _ := errcode.CodeOf(refused); code != controlstream.CodeIdentity {
		return offer{}, &answer{http.StatusServiceUnavailable, codeUnavailable, err.Error()}
	}
	return offer{}, &answer{http.StatusUnauthorized, codeUnauthorized, err.Error()}
}

// serve answers one request for an object of the offer; the answer it
// returns, if any, is still to be sent.
func (r *Relay) serve(w http.ResponseWriter, req *http.Request, of offer, k kind, arg string) *answer {
	d, err := signing.ParseDigest(arg)
	if err != nil {
		if k == kindManifest {
			return &answer{http.StatusNotFound, codeManifestUnknown, "the relay serves manifests by digest, never by tag"}
		}
		return &answer{http.StatusBadRequest, codeDigestInvalid, err.Error()}
	}
	if k == kindReferrers {
		return r.serveReferrers(w, req, of.artifacts, d)
	}
	if len(of.artifacts) == 0 && len(of.files) == 0 {
		return &answer{http.StatusNotFound, codeNameUnknown, errUnknown.Error()}
	}
	f, mediaType, err := r.object(req.Context(), of, k, d)
	if err != nil {
		return failure(err, k)
	}
	defer func() { _ = f.Close() }()
	h := w.Header()
	h.Set("Content-Type", contentType(k, mediaType))
	h.Set(headerDigest, d.String())
	h.Set("Etag", `"`+d.String()+`"`)
	http.ServeContent(w, req, "", time.Time{}, f)
	return nil
}

// object opens the manifest or blob d of the offer, with the media type of a
// manifest. A pinned file is a blob that no manifest names.
func (r *Relay) object(ctx context.Context, of offer, k kind, d revision.Digest) (*os.File, string, error) {
	if len(of.files) > 0 {
		if k != kindBlob || !of.files[d] {
			return nil, "", errUnknown
		}
		f, err := r.openPinned(ctx, d)
		return f, "", err
	}
	a, o, err := r.find(ctx, of.artifacts, k, d)
	if err != nil {
		return nil, "", err
	}
	f, err := r.open(ctx, a, o)
	return f, o.desc.MediaType, err
}

// serveReferrers answers with the signatures of the artifact d of refs. An
// artifact this replica does not know is unavailable, never without
// signatures: a client takes an empty list, and a 404, for an unsigned
// artifact, while another replica may have recorded the Revision already.
func (r *Relay) serveReferrers(w http.ResponseWriter, req *http.Request, refs []signing.Reference, d revision.Digest) *answer {
	i := slices.IndexFunc(refs, func(ref signing.Reference) bool { return ref.Digest == d })
	if i < 0 {
		return &answer{http.StatusServiceUnavailable, codeUnavailable, errUnknown.Error()}
	}
	list, err := r.signatures(req.Context(), r.artifact(refs[i]), true)
	if err != nil {
		if a := failure(err, kindReferrers); a.status != http.StatusNotFound {
			return a
		}
		return &answer{http.StatusServiceUnavailable, codeUnavailable, err.Error()}
	}
	h := w.Header()
	if want := req.URL.Query().Get(queryArtifactType); want != "" {
		h.Set(headerFilters, queryArtifactType)
		list = slices.DeleteFunc(slices.Clone(list), func(s signing.Descriptor) bool { return s.ArtifactType != want })
	}
	b, err := signing.EncodeReferrers(list)
	if err != nil {
		return failure(err, kindReferrers)
	}
	h.Set("Content-Type", signing.MediaTypeImageIndex)
	http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(b))
	return nil
}

// failure is the answer to a pull that failed: content that is not what
// its digest names, or is past its limit, is told apart from a registry
// that cannot answer, so a Node's pull fails for good or is retried as a
// pull from the registry itself would be.
func failure(err error, k kind) *answer {
	unknown := codeManifestUnknown
	if k == kindBlob {
		unknown = codeBlobUnknown
	}
	switch {
	case errors.Is(err, errUnknown), errors.Is(err, signing.ErrNotFound):
		return &answer{http.StatusNotFound, unknown, err.Error()}
	case errors.Is(err, errNotAllowed), errors.Is(err, signing.ErrDenied):
		return &answer{http.StatusForbidden, codeDenied, err.Error()}
	case errors.Is(err, signing.ErrMismatch):
		return &answer{http.StatusBadGateway, codeDigestInvalid, err.Error()}
	case errors.Is(err, signing.ErrTooLarge):
		return &answer{http.StatusBadGateway, codeSizeInvalid, err.Error()}
	case errors.Is(err, context.Canceled):
		return &answer{http.StatusServiceUnavailable, codeUnavailable, "the request or the relay ended"}
	default:
		return &answer{http.StatusServiceUnavailable, codeUnavailable, err.Error()}
	}
}

// contentType returns the media type an object is served as: a manifest's
// own, and a blob's bytes as they are.
func contentType(k kind, mediaType string) string {
	const bytes = "application/octet-stream"
	if k != kindManifest {
		return bytes
	}
	if _, _, err := mime.ParseMediaType(mediaType); err != nil {
		return bytes
	}
	return mediaType
}

// refuse sends a in the OCI error format.
func refuse(w http.ResponseWriter, a answer) {
	type entry struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	b, err := json.Marshal(struct {
		Errors []entry `json:"errors"`
	}{[]entry{{a.code, a.message}}})
	if err != nil {
		b = fmt.Appendf(nil, `{"errors":[{"code":%q}]}`, a.code)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = w.Write(b)
}
