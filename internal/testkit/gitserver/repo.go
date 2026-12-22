// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitserver

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v5/storage/memory"
)

// The commands of the Git protocol.
const (
	uploadPack  = "git-upload-pack"
	receivePack = "git-receive-pack"
)

// Repo is a repository in memory.
type Repo struct {
	shallow bool

	mu       sync.Mutex
	store    *memory.Storage
	requests []Request
	refuse   string
}

// Request is what one fetch asked for.
type Request struct {
	Depth           int
	Haves, Shallows []string
	// Objects is the number of objects the answer held.
	Objects int
}

// newRepo returns an empty repository.
func newRepo(shallow bool) *Repo { return &Repo{shallow: shallow, store: memory.NewStorage()} }

// Requests returns the fetches served so far.
func (r *Repo) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// Refuse makes the repository refuse every pushed branch with message; ""
// accepts them again.
func (r *Repo) Refuse(message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse = message
}

// Commit describes a commit to write.
type Commit struct {
	// Files are the changes to the first parent's files by path: the
	// content, or nil to delete one. Links are symbolic links by path, and
	// Modules submodules.
	Files   map[string][]byte
	Links   map[string]string
	Modules []string
	// Parents default to the tip of the branch.
	Parents []string
	// Author and Committer are NAME <EMAIL>; "" is Dev <dev@example.com>.
	Author, Committer string
	Message           string
	Time              time.Time
	// Sign returns the signature of the commit's bytes, which gpgsig holds.
	Sign func(payload []byte) string
}

// Text returns the files of a Commit from their text.
func Text(files map[string]string) map[string][]byte {
	out := map[string][]byte{}
	for p, s := range files {
		out[p] = []byte(s)
	}
	return out
}

// Commit writes a commit, moves branch to it and returns its ID.
func (r *Repo) Commit(t testing.TB, branch string, c Commit) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	name := plumbing.NewBranchReferenceName(branch)
	if c.Parents == nil {
		if ref, err := r.store.Reference(name); err == nil {
			c.Parents = []string{ref.Hash().String()}
		}
	}
	files := map[string]object.TreeEntry{}
	if len(c.Parents) > 0 {
		parent, err := object.GetCommit(r.store, plumbing.NewHash(c.Parents[0]))
		if err != nil {
			t.Fatal(err)
		}
		tree, err := parent.Tree()
		if err != nil {
			t.Fatal(err)
		}
		r.flatten(t, tree, "", files)
	}
	for p, data := range c.Files {
		if data == nil {
			delete(files, p)
			continue
		}
		files[p] = object.TreeEntry{Mode: filemode.Regular, Hash: r.put(t, plumbing.BlobObject, data)}
	}
	for p, target := range c.Links {
		files[p] = object.TreeEntry{Mode: filemode.Symlink, Hash: r.put(t, plumbing.BlobObject, []byte(target))}
	}
	for _, p := range c.Modules {
		files[p] = object.TreeEntry{Mode: filemode.Submodule, Hash: plumbing.NewHash(strings.Repeat("ab", 20))}
	}
	var b bytes.Buffer
	_, _ = fmt.Fprintf(&b, "tree %s\n", r.tree(t, files))
	for _, p := range c.Parents {
		_, _ = fmt.Fprintf(&b, "parent %s\n", p)
	}
	const someone = "Dev <dev@example.com>"
	if c.Author == "" {
		c.Author = someone
	}
	if c.Committer == "" {
		c.Committer = c.Author
	}
	if c.Time.IsZero() {
		c.Time = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	}
	_, _ = fmt.Fprintf(&b, "author %s %d +0000\ncommitter %s %d +0000\n", c.Author, c.Time.Unix(), c.Committer, c.Time.Unix())
	head := b.String()
	message := "\n" + c.Message + "\n"
	if c.Sign != nil {
		signature := strings.TrimSuffix(c.Sign([]byte(head+message)), "\n")
		head += "gpgsig " + strings.ReplaceAll(signature, "\n", "\n ") + "\n"
	}
	id := r.put(t, plumbing.CommitObject, []byte(head+message))
	if err := r.store.SetReference(plumbing.NewHashReference(name, id)); err != nil {
		t.Fatal(err)
	}
	return id.String()
}

// Tip returns the commit branch is at, "" when there is no such branch.
func (r *Repo) Tip(branch string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref, err := r.store.Reference(plumbing.NewBranchReferenceName(branch))
	if err != nil {
		return ""
	}
	return ref.Hash().String()
}

// Object returns the bytes of the commit id.
func (r *Repo) Object(t testing.TB, id string) []byte {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	o, err := r.store.EncodedObject(plumbing.CommitObject, plumbing.NewHash(id))
	if err != nil {
		t.Fatal(err)
	}
	return r.read(t, o)
}

// Files returns the text of every regular file of the commit id by path.
func (r *Repo) Files(t testing.TB, id string) map[string]string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := object.GetCommit(r.store, plumbing.NewHash(id))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]object.TreeEntry{}
	r.flatten(t, tree, "", entries)
	out := map[string]string{}
	for p, e := range entries {
		if e.Mode == filemode.Submodule {
			continue
		}
		o, err := r.store.EncodedObject(plumbing.BlobObject, e.Hash)
		if err != nil {
			t.Fatal(err)
		}
		out[p] = string(r.read(t, o))
	}
	return out
}

// read reads an object. The caller holds mu.
func (r *Repo) read(t testing.TB, o plumbing.EncodedObject) []byte {
	t.Helper()
	rd, err := o.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rd.Close() }()
	b, err := io.ReadAll(rd)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// put stores an object. The caller holds mu.
func (r *Repo) put(t testing.TB, kind plumbing.ObjectType, data []byte) plumbing.Hash {
	t.Helper()
	o := &plumbing.MemoryObject{}
	o.SetType(kind)
	_, _ = o.Write(data)
	h, err := r.store.SetEncodedObject(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// flatten adds the entries of tree that are not directories to out by path.
func (r *Repo) flatten(t testing.TB, tree *object.Tree, dir string, out map[string]object.TreeEntry) {
	t.Helper()
	for _, e := range tree.Entries {
		if e.Mode != filemode.Dir {
			out[dir+e.Name] = e
			continue
		}
		sub, err := object.GetTree(r.store, e.Hash)
		if err != nil {
			t.Fatal(err)
		}
		r.flatten(t, sub, dir+e.Name+"/", out)
	}
}

// tree stores the tree of files by path and returns its ID.
func (r *Repo) tree(t testing.TB, files map[string]object.TreeEntry) plumbing.Hash {
	t.Helper()
	dirs := map[string]map[string]object.TreeEntry{}
	var entries []object.TreeEntry
	for p, e := range files {
		name, rest, nested := strings.Cut(p, "/")
		if nested {
			if dirs[name] == nil {
				dirs[name] = map[string]object.TreeEntry{}
			}
			dirs[name][rest] = e
			continue
		}
		e.Name = name
		entries = append(entries, e)
	}
	for name, sub := range dirs {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: r.tree(t, sub)})
	}
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	slices.SortFunc(entries, func(a, b object.TreeEntry) int { return strings.Compare(key(a), key(b)) })
	var b bytes.Buffer
	for _, e := range entries {
		_, _ = fmt.Fprintf(&b, "%o %s\x00", uint32(e.Mode), e.Name)
		b.Write(e.Hash[:])
	}
	return r.put(t, plumbing.TreeObject, b.Bytes())
}

// advertise writes the references and capabilities of command.
func (r *Repo) advertise(w io.Writer, command string, smartHTTP bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	refs := packp.NewAdvRefs()
	if smartHTTP {
		refs.Prefix = [][]byte{[]byte("# service=" + command), pktline.Flush}
	}
	caps := []capability.Capability{capability.Sideband64k, capability.NoProgress}
	if r.shallow {
		caps = append(caps, capability.Shallow)
	}
	if command == receivePack {
		caps = []capability.Capability{capability.ReportStatus}
	}
	for _, c := range caps {
		if err := refs.Capabilities.Set(c); err != nil {
			return err
		}
	}
	for name, ref := range r.store.ReferenceStorage {
		refs.References[name.String()] = ref.Hash()
	}
	return refs.Encode(w)
}

// serve serves the request of command that in holds.
func (r *Repo) serve(in io.Reader, out io.Writer, command string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if command == receivePack {
		return r.receive(in, out)
	}
	return r.upload(in, out)
}

// upload serves a git-upload-pack request.
func (r *Repo) upload(in io.Reader, out io.Writer) error {
	req := packp.NewUploadPackRequest()
	if err := req.UploadRequest.Decode(in); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, packp.ErrEmptyInput) {
			return nil // the client had nothing to ask.
		}
		return err
	}
	lines := pktline.NewScanner(in)
	for lines.Scan() {
		line := strings.TrimSpace(string(lines.Bytes()))
		if line == "done" {
			break
		}
		if have, ok := strings.CutPrefix(line, "have "); ok {
			req.Haves = append(req.Haves, plumbing.NewHash(have))
		}
	}
	depth := 0
	if d, ok := req.Depth.(packp.DepthCommits); ok {
		depth = int(d)
	}
	wanted, boundary, err := r.reach(req.Wants, depth, nil)
	if err != nil {
		return err
	}
	had, _, err := r.reach(req.Haves, 0, req.Shallows)
	if err != nil {
		return err
	}
	skip, send := map[plumbing.Hash]bool{}, map[plumbing.Hash]bool{}
	if err := r.closure(had, skip, nil); err != nil {
		return err
	}
	if err := r.closure(wanted, send, skip); err != nil {
		return err
	}
	if depth > 0 {
		var update packp.ShallowUpdate
		for _, h := range boundary {
			if !slices.Contains(req.Shallows, h) {
				update.Shallows = append(update.Shallows, h)
			}
		}
		for _, h := range req.Shallows {
			if slices.Contains(wanted, h) && !slices.Contains(boundary, h) {
				update.Unshallows = append(update.Unshallows, h)
			}
		}
		if err := update.Encode(out); err != nil {
			return err
		}
	}
	answer := packp.ServerResponse{}
	for _, h := range req.Haves {
		if len(answer.ACKs) == 0 && r.store.HasEncodedObject(h) == nil {
			answer.ACKs = append(answer.ACKs, h)
		}
	}
	if err := answer.Encode(out, false); err != nil {
		return err
	}
	record := Request{Depth: depth, Objects: len(send)}
	for _, h := range req.Haves {
		record.Haves = append(record.Haves, h.String())
	}
	for _, h := range req.Shallows {
		record.Shallows = append(record.Shallows, h.String())
	}
	r.requests = append(r.requests, record)
	var pack io.Writer = out
	if req.Capabilities.Supports(capability.Sideband64k) {
		pack = sideband.NewMuxer(sideband.Sideband64k, out)
	}
	hashes := slices.SortedFunc(maps.Keys(send), func(a, b plumbing.Hash) int { return bytes.Compare(a[:], b[:]) })
	if _, err := packfile.NewEncoder(pack, r.store, false).Encode(hashes, 10); err != nil {
		return err
	}
	if req.Capabilities.Supports(capability.Sideband64k) {
		return pktline.NewEncoder(out).Flush()
	}
	return nil
}

// reach returns the commits reachable from starts, at most depth deep for a
// depth over 0 and not below the commits of stops, and those at the depth
// whose parents it left out.
func (r *Repo) reach(starts []plumbing.Hash, depth int, stops []plumbing.Hash) (all, boundary []plumbing.Hash, err error) {
	seen := map[plumbing.Hash]bool{}
	level := starts
	for d := 1; len(level) > 0; d++ {
		var next []plumbing.Hash
		for _, h := range level {
			if seen[h] {
				continue
			}
			c, err := object.GetCommit(r.store, h)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				continue // the client has a commit this repository never had.
			}
			if err != nil {
				return nil, nil, err
			}
			seen[h] = true
			all = append(all, h)
			switch {
			case slices.Contains(stops, h):
			case d == depth:
				if len(c.ParentHashes) > 0 {
					boundary = append(boundary, h)
				}
			default:
				next = append(next, c.ParentHashes...)
			}
		}
		if d == depth {
			break
		}
		level = next
	}
	return all, boundary, nil
}

// closure adds commits and everything their trees hold to out, but for the
// objects of skip.
func (r *Repo) closure(commits []plumbing.Hash, out, skip map[plumbing.Hash]bool) error {
	var tree func(h plumbing.Hash) error
	tree = func(h plumbing.Hash) error {
		if out[h] || skip[h] {
			return nil
		}
		out[h] = true
		t, err := object.GetTree(r.store, h)
		if err != nil {
			return err
		}
		for _, e := range t.Entries {
			switch e.Mode {
			case filemode.Dir:
				if err := tree(e.Hash); err != nil {
					return err
				}
			case filemode.Submodule:
			default:
				if !skip[e.Hash] {
					out[e.Hash] = true
				}
			}
		}
		return nil
	}
	for _, h := range commits {
		c, err := object.GetCommit(r.store, h)
		if err != nil {
			return err
		}
		if !skip[h] {
			out[h] = true
		}
		if err := tree(c.TreeHash); err != nil {
			return err
		}
	}
	return nil
}

// receive serves a git-receive-pack request.
func (r *Repo) receive(in io.Reader, out io.Writer) error {
	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(in); err != nil {
		if errors.Is(err, packp.ErrEmpty) || errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	report := packp.NewReportStatus()
	report.UnpackStatus = "ok"
	if err := packfile.UpdateObjectStorage(r.store, req.Packfile); err != nil {
		report.UnpackStatus = err.Error()
	}
	for _, c := range req.Commands {
		status := "ok"
		current, err := r.store.Reference(c.Name)
		switch {
		case r.refuse != "":
			status = r.refuse
		case err == nil && current.Hash() != c.Old, err != nil && !c.Old.IsZero():
			status = "failed to update ref"
		default:
			if err := r.store.SetReference(plumbing.NewHashReference(c.Name, c.New)); err != nil {
				status = err.Error()
			}
		}
		report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{ReferenceName: c.Name, Status: status})
	}
	return report.Encode(out)
}
