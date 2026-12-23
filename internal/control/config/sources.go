// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Defaults of the git settings, which Parse fills in.
const (
	// DefaultBranch is the tracked branch of a repository that names none.
	DefaultBranch = "main"
	// DefaultDirectory is the Bundle directory of the git.url repository
	// and of a git.bundles[] entry that names none.
	DefaultDirectory = "bundle"
)

// Schemes of a repository URL.
const (
	// SchemeHTTPS is Git's smart HTTP over TLS.
	SchemeHTTPS = "https"
	// SchemeSSH is Git over SSH.
	SchemeSSH = "ssh"
)

// defaultSSHUser is the user of an SSH URL that names none, the one every
// forge serves Git to.
const defaultSSHUser = "git"

// Remote is a parsed repository URL.
type Remote struct {
	// Scheme is SchemeHTTPS or SchemeSSH.
	Scheme string
	// User is the SSH user; empty over HTTPS.
	User string
	// Host is the server's DNS name or IP address, without brackets.
	Host string
	// Port is the server's port, the scheme's default when the URL names
	// none.
	Port uint16
	// Path is the repository's path on the server: absolute, or relative
	// to the SSH user's home in the [USER@]HOST:PATH form.
	Path string
}

// Address returns the server's host:port.
func (r Remote) Address() string { return net.JoinHostPort(r.Host, strconv.Itoa(int(r.Port))) }

// ParseRemote parses a repository URL: https://HOST[:PORT]/PATH,
// ssh://[USER@]HOST[:PORT]/PATH or [USER@]HOST:PATH, the user git unless
// named. A URL never holds a credential, since credentialsFile does, so it
// can be logged and audited as written; there is no cleartext Git
// connection.
func ParseRemote(raw string) (Remote, error) {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\'' }) {
		return Remote{}, errors.New("a repository URL holds no space, quote or control character")
	}
	if !strings.Contains(raw, "://") {
		return parseSCP(raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Remote{}, errors.New("not a URL")
	}
	r := Remote{Scheme: u.Scheme, Host: u.Hostname(), Path: u.Path}
	switch u.Scheme {
	case SchemeHTTPS:
		if u.User != nil {
			return Remote{}, errors.New("an https URL names no user or password: credentialsFile holds them")
		}
		r.Port = 443
	case SchemeSSH:
		r.User, r.Port = defaultSSHUser, 22
		if u.User != nil {
			if _, ok := u.User.Password(); ok {
				return Remote{}, errors.New("a repository URL holds no password: credentialsFile holds the SSH key")
			}
			r.User = u.User.Username()
		}
	default:
		return Remote{}, fmt.Errorf("scheme %q is not https or ssh", u.Scheme)
	}
	if strings.ContainsAny(raw, "?#") {
		return Remote{}, errors.New("a repository URL holds no query or fragment")
	}
	if p := u.Port(); p != "" {
		if r.Port, err = netaddr.ParsePort(p); err != nil {
			return Remote{}, err
		}
	}
	return r, r.check()
}

// parseSCP parses the [USER@]HOST:PATH form.
func parseSCP(raw string) (Remote, error) {
	r := Remote{Scheme: SchemeSSH, User: defaultSSHUser, Port: 22}
	if user, rest, ok := strings.Cut(raw, "@"); ok {
		r.User, raw = user, rest
	}
	sep := strings.IndexByte(raw, ':')
	if strings.HasPrefix(raw, "[") {
		sep = strings.Index(raw, "]:") + 1
	}
	if sep < 1 {
		return Remote{}, errors.New("not https://HOST/PATH, ssh://[USER@]HOST/PATH or [USER@]HOST:PATH")
	}
	r.Host, r.Path = strings.Trim(raw[:sep], "[]"), raw[sep+1:]
	return r, r.check()
}

// check checks the parts every form shares.
func (r Remote) check() error {
	if _, err := netip.ParseAddr(r.Host); err != nil {
		if err := netaddr.CheckName(r.Host); err != nil {
			return fmt.Errorf("the host is neither an IP address nor a DNS name: %w", err)
		}
	}
	if r.Scheme == SchemeSSH && !regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`).MatchString(r.User) {
		return errors.New("the SSH user is not a user name")
	}
	if p := strings.Trim(r.Path, "/"); p == "" || strings.HasPrefix(r.Path, "-") || slices.Contains(strings.Split(p, "/"), "..") {
		return errors.New("the URL names no repository path")
	}
	return nil
}

// Repositories returns the distinct repository branches Ruralz Control
// tracks, the git.url one first; none without git.url.
func (c *Config) Repositories() []Repository {
	if c.Git.URL == "" {
		return nil
	}
	out := []Repository{c.Git.Repository}
	for _, b := range c.Git.Bundles {
		if !slices.Contains(out, b.Repository) {
			out = append(out, b.Repository)
		}
	}
	return out
}

// BundleOf returns where the Bundle of an Environment comes from: the
// repository and the directory of the git.bundles[] entry that binds the
// Environment, else the default Bundle of the git.url repository. ok is
// false without git.url, and for an Environment of crd.bindings[], whose
// Bundle is the object set of its namespace.
func (c *Config) BundleOf(environment string) (r Repository, directory string, ok bool) {
	if c.Git.URL == "" || slices.ContainsFunc(c.CRD.Bindings, func(b CRDBinding) bool { return b.Environment == environment }) {
		return Repository{}, "", false
	}
	for _, b := range c.Git.Bundles {
		if slices.Contains(b.Environments, environment) {
			return b.Repository, b.Directory, true
		}
	}
	return c.Git.Repository, DefaultDirectory, true
}

// sources checks the settings of the Git sources, the webhooks, the
// registry allowlist and the ungated sources, and fills in the git
// defaults.
func (c *Config) sources() error {
	if err := c.gitSources(); err != nil {
		return err
	}
	for i, w := range c.Webhooks {
		name := fmt.Sprintf("webhooks[%d]", i)
		if !slices.ContainsFunc(c.Repositories(), func(r Repository) bool { return r.URL == w.Source }) {
			return fmt.Errorf("%s.source %q is neither git.url nor the url of a git.bundles[] entry", name, w.Source)
		}
		if w.SecretFile == "" {
			return fmt.Errorf("%s needs secretFile", name)
		}
	}
	for i, r := range c.Registries {
		if err := signing.CheckRegistry(r.Host); err != nil {
			return fmt.Errorf("registries[%d].host: %w", i, err)
		}
		if slices.ContainsFunc(c.Registries[:i], func(o Registry) bool { return strings.EqualFold(o.Host, r.Host) }) {
			return fmt.Errorf("registries[%d].host %q is listed twice", i, r.Host)
		}
		for j, h := range r.RedirectHosts {
			if err := signing.CheckRegistry(h); err != nil {
				return fmt.Errorf("registries[%d].redirectHosts[%d]: %w", i, j, err)
			}
			if slices.ContainsFunc(r.RedirectHosts[:j], func(o string) bool { return strings.EqualFold(o, h) }) {
				return fmt.Errorf("registries[%d].redirectHosts[%d] %q is listed twice", i, j, h)
			}
		}
	}
	for i, e := range c.Sources.AllowUngated {
		if err := netaddr.CheckLabel(e); err != nil {
			return fmt.Errorf("sources.allowUngated[%d] %q is not an Environment name: %w", i, e, err)
		}
	}
	return nil
}

// gitSources checks and resolves the git settings.
func (c *Config) gitSources() error {
	g := &c.Git
	if g.URL == "" {
		if g.Repository != (Repository{}) || len(g.Bundles) > 0 {
			return errors.New("the git settings need git.url: without it, no Git source runs")
		}
		return nil
	}
	if err := g.resolve("git"); err != nil {
		return err
	}
	bound := map[string]string{}
	for _, b := range c.CRD.Bindings {
		bound[b.Environment] = "crd.bindings[]"
	}
	for i := range g.Bundles {
		b, name := &g.Bundles[i], fmt.Sprintf("git.bundles[%d]", i)
		if b.URL == "" {
			return fmt.Errorf("%s needs url", name)
		}
		if err := b.resolve(name); err != nil {
			return err
		}
		if other, ok := g.tracks(b.URL, b.Branch, i); ok && other != b.Repository {
			return fmt.Errorf("%s: branch %s of %s is tracked already, with another credentialsFile, knownHostsFile or caFile", name, b.Branch, b.URL)
		}
		b.Directory = cmp.Or(b.Directory, DefaultDirectory)
		if path.IsAbs(b.Directory) || path.Clean(b.Directory) != b.Directory || b.Directory == ".." || strings.HasPrefix(b.Directory, "../") ||
			slices.Contains(strings.Split(b.Directory, "/"), ".git") || strings.Contains(b.Directory, `\`) {
			return fmt.Errorf("%s.directory %q is not a clean path below the repository's root, or . for the root", name, b.Directory)
		}
		if len(b.Environments) == 0 {
			return fmt.Errorf("%s needs environments[]", name)
		}
		for _, e := range b.Environments {
			if err := netaddr.CheckLabel(e); err != nil {
				return fmt.Errorf("%s.environments: %q is not an Environment name: %w", name, e, err)
			}
			if other, ok := bound[e]; ok {
				return fmt.Errorf("%s.environments: %s is already bound by %s, and an Environment has one source", name, e, other)
			}
			bound[e] = name
		}
	}
	return nil
}

// tracks returns the repository that git.url or one of the first n
// git.bundles[] entries tracks at a branch of url.
func (g *Git) tracks(url, branch string, n int) (Repository, bool) {
	if g.URL == url && g.Branch == branch {
		return g.Repository, true
	}
	i := slices.IndexFunc(g.Bundles[:n], func(b GitBundle) bool { return b.URL == url && b.Branch == branch })
	if i < 0 {
		return Repository{}, false
	}
	return g.Bundles[i].Repository, true
}

// resolve checks the settings of the repository that the setting name
// holds, and fills in its branch.
func (r *Repository) resolve(name string) error {
	remote, err := ParseRemote(r.URL)
	if err != nil {
		return fmt.Errorf("%s.url: %w", name, err)
	}
	r.Branch = cmp.Or(r.Branch, DefaultBranch)
	if err := checkBranch(r.Branch); err != nil {
		return fmt.Errorf("%s.branch %q: %w", name, r.Branch, err)
	}
	if remote.Scheme == SchemeHTTPS {
		if r.KnownHostsFile != "" {
			return fmt.Errorf("%s.knownHostsFile is for an SSH URL", name)
		}
		return nil
	}
	switch {
	case r.CredentialsFile == "":
		return fmt.Errorf("%s needs credentialsFile, the SSH private key of its url", name)
	case r.KnownHostsFile == "":
		return fmt.Errorf("%s needs knownHostsFile, the host keys of its SSH url", name)
	case r.CAFile != "":
		return fmt.Errorf("%s.caFile is for an https URL", name)
	}
	return nil
}

// checkBranch checks a branch name by Git's rules for a reference name
// (git-check-ref-format).
func checkBranch(b string) error {
	bad := strings.HasPrefix(b, "-") || strings.HasSuffix(b, ".") || b == "@" || strings.Contains(b, "..") || strings.Contains(b, "@{") ||
		strings.ContainsAny(b, " ~^:?*[\\") || strings.ContainsFunc(b, unicode.IsControl)
	for part := range strings.SplitSeq(b, "/") {
		bad = bad || part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock")
	}
	if bad {
		return errors.New("not a branch name")
	}
	return nil
}
