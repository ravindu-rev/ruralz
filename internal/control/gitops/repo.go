// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Codes this package raises; each is registered in internal/errcode.
const (
	// CodeFetch is RZ-CP-011: a Git fetch or its authentication failed.
	CodeFetch = "RZ-CP-011"
	// CodeWriteBack is RZ-CP-012: a write-back conflicts with the branch it
	// edits, or its push failed.
	CodeWriteBack = "RZ-CP-012"
	// CodeRequest is RZ-CP-025: a request that cannot be done as it was
	// made, such as an edit of a path outside the Bundle.
	CodeRequest = "RZ-CP-025"
)

// Bounds of a tracked branch
// (docs/architecture/04-control-plane-and-gitops.md "GitOps model").
const (
	// FetchTimeout bounds one fetch or push: 5 min (target).
	FetchTimeout = 5 * time.Minute
	// MaxHistory is the most commits a fetch reaches below the branch's tip
	// when it looks for an earlier recorded commit (target).
	MaxHistory = 1000
	// firstHistory is what a fetch asks for before it asks for MaxHistory.
	firstHistory = 50
	// maxPacks is the packs a repository gathers, one per fetch, before it
	// is fetched anew.
	maxPacks = 100
	// maxRefsBytes bounds what a server sends beside a pack: its references
	// and the messages of the exchange.
	maxRefsBytes = 64 << 20
	// maxCommitBytes and maxTreeBytes bound the objects read whole.
	maxCommitBytes = 1 << 20
	maxTreeBytes   = 64 << 20
)

// trackedRef keeps the fetched tip in the repository on disk.
const trackedRef = plumbing.ReferenceName("refs/heads/ruralz-tracked")

// packLimits bound a fetched pack before anything reads its objects, so a
// commit cannot exhaust the memory or the disk of the leader.
type packLimits struct {
	// bytes is the pack's size, and the size a repository may keep.
	bytes int64
	// objects is the number of objects, object the size of the largest and
	// unpacked of all together.
	objects  uint32
	object   int64
	unpacked int64
}

// defaultPackLimits are the limits of docs/architecture/
// 04-control-plane-and-gitops.md "GitOps model" (target).
func defaultPackLimits() packLimits {
	return packLimits{bytes: 256 << 20, objects: 500_000, object: 100 << 20, unpacked: 1 << 30}
}

// errTooLarge reports a pack over the limits.
var errTooLarge = errors.New("the branch passes the limits of a fetch")

// Repo is one tracked branch, kept as a bare repository on disk. It is safe
// for concurrent use.
type Repo struct {
	r      config.Repository
	dir    string
	proxy  func(*http.Request) (*url.URL, error)
	limits packLimits

	// fetching serializes exchanges with the server.
	fetching sync.Mutex
	// depth is the history fetched below tip, 0 before this process fetched
	// it; both are guarded by fetching.
	tip   plumbing.Hash
	depth int

	// mu guards git: go-git's storage is not safe for concurrent use.
	mu  sync.Mutex
	git *git.Repository

	// damaged reports a read that failed on the repository on disk, or a panic
	// in what used it, which the next fetch then replaces.
	damaged atomic.Bool
}

// NewRepo returns the tracked branch r, kept below dir.
func NewRepo(dir string, r config.Repository, proxy func(*http.Request) (*url.URL, error)) *Repo {
	return &Repo{r: r, dir: filepath.Join(dir, dirName(r)), proxy: proxy, limits: defaultPackLimits()}
}

// dirName names the directory of a tracked branch: every setting is part of
// it, so no two sources share a repository on disk.
func dirName(r config.Repository) string {
	b, _ := json.Marshal(r) // a struct of strings always encodes.
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// incoming is what follows a repository's directory name in the names of
// the files its packs are spooled to.
const incoming = ".incoming-"

// Sweep deletes the repositories below dir that belong to none of keep.
func Sweep(dir string, keep []config.Repository) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		name, _, _ := strings.Cut(e.Name(), incoming)
		if !slices.ContainsFunc(keep, func(r config.Repository) bool { return dirName(r) == name }) {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// Fetch brings the tip of the tracked branch into the repository and
// returns its commit ID. The fetch is shallow: the tip alone, unless known
// names commits recorded before, below which it looks for them up to
// MaxHistory commits deep. A tip that is not a commit Git writes is an error
// too, and every error matches RZ-CP-011.
func (r *Repo) Fetch(ctx context.Context, known []string) (string, error) {
	r.fetching.Lock()
	defer r.fetching.Unlock()
	ctx, cancel := context.WithTimeoutCause(ctx, FetchTimeout, fmt.Errorf("no answer within %s", FetchTimeout))
	defer cancel()
	done := false
	defer r.doubt(&done)
	tip, err := r.fetch(ctx, known)
	done = true
	if err == nil {
		if _, err = r.Commit(tip.String()); errors.Is(err, errMissing) {
			r.damaged.Store(true)
		}
	}
	if err != nil {
		return "", errcode.Errorf(CodeFetch, "fetch branch %s of %s: %w", r.r.Branch, r.r.URL, err)
	}
	return tip.String(), nil
}

// doubt marks the repository on disk as damaged unless its use is done: a panic
// ended it, and nobody knows what it left there.
func (r *Repo) doubt(done *bool) {
	if !*done {
		r.damaged.Store(true)
	}
}

// fetch runs the exchanges of one Fetch.
func (r *Repo) fetch(ctx context.Context, known []string) (plumbing.Hash, error) {
	if r.damaged.Load() {
		if err := r.drop(); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	known = slices.DeleteFunc(slices.Clone(known), func(id string) bool { return !plumbing.IsHash(id) })
	slices.Sort(known)
	known = slices.Compact(known)
	depth := 1
	if len(known) > 0 {
		depth = firstHistory
	}
	if err := r.exchange(ctx, depth); err != nil {
		if depth == 1 || !errors.Is(err, errTooLarge) {
			return plumbing.ZeroHash, err
		}
		// The branch's history passes a limit its newest commit may not:
		// what the history would tell is then unknown.
		if err := r.exchange(ctx, 1); err != nil {
			return plumbing.ZeroHash, err
		}
		return r.tip, nil
	}
	if r.depth >= MaxHistory {
		return r.tip, nil
	}
	for _, c := range known {
		span, err := r.Since(ctx, r.tip.String(), c)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if !span.Complete && span.Truncated {
			if err := r.exchange(ctx, MaxHistory); err != nil && !errors.Is(err, errTooLarge) {
				return plumbing.ZeroHash, err
			}
			// Deeper history that passes the limits stays unknown, and is
			// not asked for again below this tip.
			r.depth = MaxHistory
			break
		}
	}
	return r.tip, nil
}

// exchange asks the server for the branch's tip and, unless the repository
// has it already with that much history, fetches it depth commits deep.
func (r *Repo) exchange(ctx context.Context, depth int) error {
	var err error
	for range maxSessions {
		if err = r.session(ctx, depth); !errors.Is(err, errHungUp) {
			return err
		}
	}
	return err
}

// session runs an exchange in one session with the server.
func (r *Repo) session(ctx context.Context, depth int) error {
	l, err := dial(ctx, r.r, r.proxy, r.limits.bytes+maxRefsBytes)
	if err != nil {
		return err
	}
	defer l.close()
	s, refs, err := l.upload(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	tip, ok := refs.References["refs/heads/"+r.r.Branch]
	if !ok {
		return fmt.Errorf("the repository has no branch %s", r.r.Branch)
	}
	if tip == r.tip && r.depth >= depth {
		return nil
	}
	req, err := r.request(refs, tip, depth)
	if err != nil {
		return err
	}
	pack, update, err := r.download(ctx, l, s, req)
	if err != nil {
		return err
	}
	if pack != "" {
		defer func() { _ = os.Remove(pack) }()
	}
	if err := r.store(ctx, pack, update, tip); err != nil {
		// A repository on disk that cannot take the pack, damaged or full,
		// is fetched anew the next time.
		return errors.Join(err, r.drop())
	}
	r.tip, r.depth = tip, depth
	if !r.outgrown() {
		return nil
	}
	// The packs of many fetches are replaced by one: a fresh repository
	// holds one pack within the limits, so this runs once.
	if err := r.drop(); err != nil {
		return err
	}
	return r.exchange(ctx, depth)
}

// request builds the upload-pack request for tip.
func (r *Repo) request(refs *packp.AdvRefs, tip plumbing.Hash, depth int) (*packp.UploadPackRequest, error) {
	req := packp.NewUploadPackRequestFromCapabilities(refs.Capabilities)
	if refs.Capabilities.Supports(capability.NoProgress) {
		if err := req.Capabilities.Set(capability.NoProgress); err != nil {
			return nil, err
		}
	}
	req.Wants = []plumbing.Hash{tip}
	if !refs.Capabilities.Supports(capability.Shallow) {
		// Without shallow fetches the server sends the whole history, which
		// the limits still bound, and could not be told of a shallow one.
		return req, r.drop()
	}
	if err := req.Capabilities.Set(capability.Shallow); err != nil {
		return nil, err
	}
	req.Depth = packp.DepthCommits(depth)
	r.mu.Lock()
	defer r.mu.Unlock()
	g, err := r.open()
	if err != nil {
		return nil, err
	}
	if ref, err := g.Storer.Reference(trackedRef); err == nil {
		req.Haves = []plumbing.Hash{ref.Hash()}
	}
	req.Shallows, err = g.Storer.Shallow()
	return req, err
}

// open returns the repository on disk, made anew when there is none or it
// cannot be read. The caller holds mu.
func (r *Repo) open() (*git.Repository, error) {
	if r.git != nil {
		return r.git, nil
	}
	g, err := git.PlainOpen(r.dir)
	if err != nil {
		if err := os.RemoveAll(r.dir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(r.dir, 0o750); err != nil {
			return nil, err
		}
		if g, err = git.PlainInit(r.dir, true); err != nil {
			return nil, err
		}
	}
	r.git = g
	return g, nil
}

// drop deletes the repository on disk, which the next exchange fetches
// anew. The caller holds fetching.
func (r *Repo) drop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.git, r.tip, r.depth = nil, plumbing.ZeroHash, 0
	if err := os.RemoveAll(r.dir); err != nil {
		return err
	}
	r.damaged.Store(false)
	return nil
}

// outgrown reports a repository whose packs are too many or too large to
// keep.
func (r *Repo) outgrown() bool {
	entries, err := os.ReadDir(filepath.Join(r.dir, "objects", "pack"))
	if err != nil {
		return false
	}
	var size int64
	packs := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pack") {
			packs++
		}
		if info, err := e.Info(); err == nil {
			size += info.Size()
		}
	}
	return packs > maxPacks || size > 2*r.limits.bytes
}

// download sends req and spools the pack the server answers with to a file,
// "" when the server had nothing to send.
func (r *Repo) download(ctx context.Context, l *link, s transport.UploadPackSession, req *packp.UploadPackRequest) (string, packp.ShallowUpdate, error) {
	resp, err := s.UploadPack(ctx, req)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return "", packp.ShallowUpdate{}, l.fail(ctx, err)
	case errors.Is(err, transport.ErrEmptyUploadPackRequest) && req.IsEmpty():
		// The repository has all it would ask for.
		return "", packp.ShallowUpdate{}, nil
	case errors.Is(err, transport.ErrEmptyUploadPackRequest), l.hungUp(err):
		return "", packp.ShallowUpdate{}, errHungUp
	default:
		return "", packp.ShallowUpdate{}, l.fail(ctx, err)
	}
	defer func() { _ = resp.Close() }()
	var body io.Reader = resp
	switch {
	case req.Capabilities.Supports(capability.Sideband64k):
		body = sideband.NewDemuxer(sideband.Sideband64k, resp)
	case req.Capabilities.Supports(capability.Sideband):
		body = sideband.NewDemuxer(sideband.Sideband, resp)
	}
	f, err := r.incoming()
	if err != nil {
		return "", packp.ShallowUpdate{}, err
	}
	err = r.spool(f, body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		if errors.Is(err, errTooLarge) {
			return "", packp.ShallowUpdate{}, err
		}
		return "", packp.ShallowUpdate{}, l.fail(ctx, err)
	}
	return f.Name(), resp.ShallowUpdate, nil
}

// incoming creates the file the next pack is spooled to, beside the
// repository's directory, and deletes what a crash left of earlier ones.
func (r *Repo) incoming() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(r.dir), 0o750); err != nil {
		return nil, err
	}
	left, err := filepath.Glob(r.dir + incoming + "*")
	if err != nil {
		return nil, err
	}
	for _, p := range left {
		if err := os.Remove(p); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(filepath.Dir(r.dir), filepath.Base(r.dir)+incoming)
}

// spool writes a pack to f and checks it against the limits.
func (r *Repo) spool(f *os.File, pack io.Reader) error {
	n, err := io.Copy(f, io.LimitReader(pack, r.limits.bytes+1))
	if err != nil {
		if errors.Is(err, errBudget) {
			return fmt.Errorf("%w: more than %d bytes", errTooLarge, r.limits.bytes)
		}
		return err
	}
	if n > r.limits.bytes {
		return fmt.Errorf("%w: the pack holds more than %d bytes", errTooLarge, r.limits.bytes)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return r.limits.check(f)
}

// check reads the headers of a pack's objects and holds their sizes to the
// limits. A delta's header has the size of the delta, so the size of the
// object it makes is read from the delta itself.
func (l packLimits) check(pack io.ReadSeeker) error {
	s := packfile.NewScanner(pack)
	_, count, err := s.Header()
	if err != nil {
		return err
	}
	if count > l.objects {
		return fmt.Errorf("%w: the pack holds %d objects, more than %d", errTooLarge, count, l.objects)
	}
	var total int64
	add := func(size int64) error {
		if size > l.object {
			return fmt.Errorf("%w: an object of %d bytes, more than %d", errTooLarge, size, l.object)
		}
		if total += size; total > l.unpacked {
			return fmt.Errorf("%w: its objects hold more than %d bytes", errTooLarge, l.unpacked)
		}
		return nil
	}
	for range count {
		h, err := s.NextObjectHeader()
		if err != nil {
			return err
		}
		if err := add(h.Length); err != nil {
			return err
		}
		if !h.Type.IsDelta() {
			// NextObjectHeader inflates and discards the object it skips.
			continue
		}
		var head prefix
		if _, _, err := s.NextObject(&head); err != nil {
			return err
		}
		size, err := deltaTarget(head.b)
		if err != nil {
			return err
		}
		if err := add(size); err != nil {
			return err
		}
	}
	return nil
}

// prefix keeps the first bytes written to it.
type prefix struct{ b []byte }

// maxDeltaHead is the most bytes the two sizes at the head of a delta take.
const maxDeltaHead = 20

func (p *prefix) Write(b []byte) (int, error) {
	if n := min(maxDeltaHead-len(p.b), len(b)); n > 0 {
		p.b = append(p.b, b[:n]...)
	}
	return len(b), nil
}

// deltaTarget returns the size of the object a delta makes, the second of
// the two sizes at its head (gitformat-pack, "Deltified representation").
func deltaTarget(head []byte) (int64, error) {
	var size int64
	for range 2 {
		size = 0
		for shift := 0; ; shift += 7 {
			if len(head) == 0 || shift > 56 {
				return 0, errors.New("a delta of the pack has no sizes")
			}
			b := head[0]
			head = head[1:]
			size |= int64(b&0x7f) << shift
			if b&0x80 == 0 {
				break
			}
		}
	}
	return size, nil
}

// store adds a checked pack to the repository, with the new boundary of its
// history, and records the tip it was fetched for.
func (r *Repo) store(ctx context.Context, pack string, update packp.ShallowUpdate, tip plumbing.Hash) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	g, err := r.open()
	if err != nil {
		return err
	}
	if pack != "" {
		if err := addPack(g, pack); err != nil {
			return err
		}
	}
	if err := g.Storer.HasEncodedObject(tip); err != nil {
		return fmt.Errorf("the server sent no commit %s: %w", tip, err)
	}
	shallows, err := g.Storer.Shallow()
	if err != nil {
		return err
	}
	shallows = slices.DeleteFunc(append(shallows, update.Shallows...), func(h plumbing.Hash) bool { return slices.Contains(update.Unshallows, h) })
	slices.SortFunc(shallows, func(a, b plumbing.Hash) int { return slices.Compare(a[:], b[:]) })
	if err := g.Storer.SetShallow(slices.Compact(shallows)); err != nil {
		return err
	}
	return g.Storer.SetReference(plumbing.NewHashReference(trackedRef, tip))
}

// addPack stores the objects of the pack at path; a pack without objects
// adds none.
func addPack(g *git.Repository, path string) error {
	f, err := os.Open(path) //nolint:gosec // G304: the file download just wrote.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, count, err := packfile.NewScanner(f).Header(); err != nil || count == 0 {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return packfile.UpdateObjectStorage(g.Storer, f)
}

// errMissing reports an object the repository does not hold, and errKind
// one that is of another type than was asked for.
var (
	errMissing = errors.New("the repository does not hold the object")
	errKind    = errors.New("the object is of another type")
)

// object returns the bytes of an object of at most limit bytes. An object
// that cannot be read marks the repository as damaged, but not a commit it
// does not hold: that may lie below the fetched history.
func (r *Repo) object(kind plumbing.ObjectType, h plumbing.Hash, limit int64) ([]byte, error) {
	done := false
	defer r.doubt(&done)
	b, err := r.read(kind, h, limit)
	done = true
	switch {
	case err == nil, isTooLarge(err), errors.Is(err, errKind), kind == plumbing.CommitObject && errors.Is(err, errMissing):
	default:
		r.damaged.Store(true)
	}
	return b, err
}

// read reads an object for object.
func (r *Repo) read(kind plumbing.ObjectType, h plumbing.Hash, limit int64) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, err := r.open()
	if err != nil {
		return nil, err
	}
	size, err := g.Storer.EncodedObjectSize(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, fmt.Errorf("%w: %s %s", errMissing, kind, h)
	}
	if err != nil {
		return nil, err
	}
	if size > limit {
		return nil, &sizeError{size: size, limit: limit}
	}
	o, err := g.Storer.EncodedObject(kind, h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, fmt.Errorf("%w: %s is no %s", errKind, h, kind)
	}
	if err != nil {
		return nil, err
	}
	rd, err := o.Reader()
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(rd)
	if closeErr := rd.Close(); err == nil {
		err = closeErr
	}
	return b, err
}

// size returns the size of an object.
func (r *Repo) size(h plumbing.Hash) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, err := r.open()
	if err != nil {
		return 0, err
	}
	done := false
	defer r.doubt(&done)
	n, err := g.Storer.EncodedObjectSize(h)
	done = true
	if err != nil {
		r.damaged.Store(true)
	}
	return n, err
}

// sizeError reports an object too large to read.
type sizeError struct{ size, limit int64 }

func (e *sizeError) Error() string {
	return fmt.Sprintf("an object of %d bytes, more than the %d read", e.size, e.limit)
}

// Commit returns the commit named by the hexadecimal id.
func (r *Repo) Commit(id string) (*gitsig.Commit, error) {
	if !plumbing.IsHash(id) {
		return nil, fmt.Errorf("%q is not a commit ID", id)
	}
	b, err := r.object(plumbing.CommitObject, plumbing.NewHash(id), maxCommitBytes)
	if err != nil {
		return nil, err
	}
	return gitsig.ParseCommit(b)
}
