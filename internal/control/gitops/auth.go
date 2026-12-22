// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"

	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// tokenUser is the user name sent with a bare token: forges read the token
// from the password of HTTP Basic authentication and take any name.
const tokenUser = "git"

// maxSecretBytes bounds a credentials or known hosts file.
const maxSecretBytes = 1 << 20

// readSecret reads a file the process configuration names.
func readSecret(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a path of the operator's process configuration.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err == nil && len(b) > maxSecretBytes {
		err = fmt.Errorf("%s holds more than %d bytes", path, maxSecretBytes)
	}
	return b, err
}

// httpAuth reads the credentials of an https URL from path: one line, TOKEN
// or USER:TOKEN for HTTP Basic authentication, or Bearer TOKEN. Without a
// file, requests are anonymous. The file is read for every connection, so a
// rotated token applies to the next one.
func httpAuth(path string) (transport.AuthMethod, error) {
	if path == "" {
		return nil, nil //nolint:nilnil // no credentials is anonymous access.
	}
	b, err := readSecret(path)
	if err != nil {
		return nil, err
	}
	line := strings.TrimSpace(string(b))
	switch {
	case line == "":
		return nil, fmt.Errorf("credentialsFile %s is empty", path)
	case strings.ContainsAny(line, "\r\n"):
		return nil, fmt.Errorf("credentialsFile %s holds more than one line: it holds TOKEN, USER:TOKEN or Bearer TOKEN", path)
	}
	if token, ok := strings.CutPrefix(line, "Bearer "); ok {
		return &githttp.TokenAuth{Token: strings.TrimSpace(token)}, nil
	}
	if user, token, ok := strings.Cut(line, ":"); ok {
		return &githttp.BasicAuth{Username: user, Password: token}, nil
	}
	return &githttp.BasicAuth{Username: tokenUser, Password: line}, nil
}

// sshAuth reads the private key and the host keys of an SSH URL. The server
// must prove a key that knownHostsFile lists for exactly the URL's host and
// port, signed with an algorithm other than SHA-1's.
func sshAuth(r config.Repository, remote config.Remote) (transport.AuthMethod, error) {
	b, err := readSecret(r.CredentialsFile)
	if err != nil {
		return nil, err
	}
	keys, err := gitssh.NewPublicKeys(remote.User, b, "")
	if err != nil {
		// The library's error can hold no part of the key, but it does not
		// say which file is wrong.
		return nil, fmt.Errorf("credentialsFile %s is not an SSH private key without a passphrase: %w", r.CredentialsFile, err)
	}
	if _, err := readSecret(r.KnownHostsFile); err != nil {
		return nil, err
	}
	known, err := gitssh.NewKnownHostsDb(r.KnownHostsFile)
	if err != nil {
		return nil, fmt.Errorf("knownHostsFile %s: %w", r.KnownHostsFile, err)
	}
	for _, a := range known.HostKeyAlgorithms(remote.Address()) {
		if !sha1HostKey(a) {
			keys.HostKeyAlgorithms = append(keys.HostKeyAlgorithms, a)
		}
	}
	if len(keys.HostKeyAlgorithms) == 0 {
		return nil, fmt.Errorf("%w: knownHostsFile %s lists no key of %s", errHostKey, r.KnownHostsFile, remote.Address())
	}
	keys.HostKeyCallback = rehost(known.HostKeyCallback(), remote)
	return keys, nil
}

// errHostKey reports a server whose host key knownHostsFile does not hold.
var errHostKey = errors.New("the SSH server's host key is unknown")

// sha1HostKey reports a host key algorithm that signs with SHA-1.
func sha1HostKey(algorithm string) bool {
	switch algorithm {
	case "ssh-rsa", "ssh-dss", "ssh-rsa-cert-v01@openssh.com", "ssh-dss-cert-v01@openssh.com":
		return true
	}
	return false
}
