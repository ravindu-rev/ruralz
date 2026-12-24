// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// SSH key types (RFC 8709, RFC 5656, RFC 8332 and OpenSSH's PROTOCOL.u2f).
const (
	typeEd25519   = "ssh-ed25519"
	typeRSA       = "ssh-rsa"
	typeP256      = "ecdsa-sha2-nistp256"
	typeP384      = "ecdsa-sha2-nistp384"
	typeP521      = "ecdsa-sha2-nistp521"
	typeSKEd25519 = "sk-ssh-ed25519@openssh.com"
	typeSKP256    = "sk-ecdsa-sha2-nistp256@openssh.com"
)

// Bounds of an RSA modulus, the lower one that of every other RSA key
// Ruralz trusts.
const (
	minRSABits = 2048
	maxRSABits = 16384
)

// OpenSSH signature format (PROTOCOL.sshsig).
const (
	sshsigMagic     = "SSHSIG"
	sshsigVersion   = 1
	sshsigNamespace = "git"
	// flagUserPresent is the flag a security key sets once its owner
	// touched it.
	flagUserPresent = 0x01
)

// errWire reports bytes that end early or late for their form.
var errWire = errors.New("malformed SSH data")

// wire reads the SSH wire format (RFC 4251 section 5).
type wire struct {
	b   []byte
	err error
}

// take returns the next n bytes.
func (w *wire) take(n int) []byte {
	if w.err != nil || n > len(w.b) {
		w.err = errWire
		return nil
	}
	out := w.b[:n]
	w.b = w.b[n:]
	return out
}

// uint32 returns the next uint32.
func (w *wire) uint32() uint32 {
	b := w.take(4)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint32(b)
}

// string returns the next string.
func (w *wire) string() []byte {
	n := w.uint32()
	if uint64(n) > uint64(len(w.b)) {
		w.err = errWire
		return nil
	}
	return w.take(int(n))
}

// mpint returns the next positive multiple precision integer.
func (w *wire) mpint() *big.Int {
	b := w.string()
	if len(b) == 0 || b[0]&0x80 != 0 {
		w.err = errWire
		return new(big.Int)
	}
	return new(big.Int).SetBytes(b)
}

// end reports an error unless every byte was read.
func (w *wire) end() error {
	if w.err == nil && len(w.b) != 0 {
		w.err = errWire
	}
	return w.err
}

// appendString appends s as an SSH string.
func appendString(b []byte, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s))) //nolint:gosec // G115: the strings are at most a hash and short names.
	return append(b, s...)
}

// sshPublic is a parsed SSH public key.
type sshPublic struct {
	blob []byte
	// verify checks sig, the signature blob after its format name, over
	// message.
	verify func(format string, sig *wire, message []byte) error
}

// parseAuthorizedKey parses TYPE BASE64 [COMMENT].
func parseAuthorizedKey(line string) (Key, sshPublic, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 || strings.ContainsAny(strings.TrimSpace(line), "\r\n") {
		return Key{}, sshPublic{}, fmt.Errorf("%w: want an SSH public key, TYPE BASE64 on one line, or an armored OpenPGP public key block", ErrKey)
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return Key{}, sshPublic{}, fmt.Errorf("%w: the SSH key is not TYPE BASE64: options are not taken", ErrKey)
	}
	typ, pub, err := parseSSHPublic(blob)
	if err != nil {
		return Key{}, sshPublic{}, fmt.Errorf("%w: %w", ErrKey, err)
	}
	if typ != fields[0] {
		return Key{}, sshPublic{}, fmt.Errorf("%w: the key is of type %q, not %q", ErrKey, typ, fields[0])
	}
	return Key{Kind: KindSSH, Fingerprint: sshFingerprint(blob), Public: typ + " " + fields[1]}, pub, nil
}

// sshFingerprint returns the fingerprint of a public key blob, as
// ssh-keygen -l prints it.
func sshFingerprint(blob []byte) string {
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// parseSSHPublic parses a public key blob.
func parseSSHPublic(blob []byte) (string, sshPublic, error) {
	w := &wire{b: blob}
	typ := string(w.string())
	pub := sshPublic{blob: blob}
	switch typ {
	case typeEd25519, typeSKEd25519:
		key := ed25519.PublicKey(w.string())
		application := securityKeyApplication(typ, w)
		if err := w.end(); err != nil {
			return "", sshPublic{}, err
		}
		if len(key) != ed25519.PublicKeySize {
			return "", sshPublic{}, errWire
		}
		pub.verify = func(format string, sig *wire, message []byte) error {
			s := sig.string()
			if err := checkFormat(format, typ); err != nil {
				return err
			}
			signed, err := signedMessage(typ, application, sig, message)
			if err != nil {
				return err
			}
			if !ed25519.Verify(key, signed, s) {
				return errors.New("the signature is not the key's")
			}
			return nil
		}
	case typeP256, typeP384, typeP521, typeSKP256:
		curve, name, sum := ecdsaParameters(typ)
		if string(w.string()) != name {
			return "", sshPublic{}, errWire
		}
		point := w.string()
		application := securityKeyApplication(typ, w)
		if err := w.end(); err != nil {
			return "", sshPublic{}, err
		}
		key, err := ecdsa.ParseUncompressedPublicKey(curve, point)
		if err != nil {
			return "", sshPublic{}, err
		}
		pub.verify = func(format string, sig *wire, message []byte) error {
			rs := &wire{b: sig.string()}
			r, s := rs.mpint(), rs.mpint()
			if err := errors.Join(rs.end(), checkFormat(format, typ)); err != nil {
				return err
			}
			signed, err := signedMessage(typ, application, sig, message)
			if err != nil {
				return err
			}
			if !ecdsa.Verify(key, sum(signed), r, s) {
				return errors.New("the signature is not the key's")
			}
			return nil
		}
	case typeRSA:
		e, n := w.mpint(), w.mpint()
		if err := w.end(); err != nil {
			return "", sshPublic{}, err
		}
		if bits := n.BitLen(); bits < minRSABits || bits > maxRSABits || !e.IsInt64() || e.Int64() > 1<<31-1 {
			return "", sshPublic{}, fmt.Errorf("an RSA key has %d to %d bits", minRSABits, maxRSABits)
		}
		key := &rsa.PublicKey{N: n, E: int(e.Int64())}
		pub.verify = func(format string, sig *wire, message []byte) error {
			s := sig.string()
			if err := sig.end(); err != nil {
				return err
			}
			switch format {
			case "rsa-sha2-256":
				h := sha256.Sum256(message)
				return rsa.VerifyPKCS1v15(key, crypto.SHA256, h[:], s)
			case "rsa-sha2-512":
				h := sha512.Sum512(message)
				return rsa.VerifyPKCS1v15(key, crypto.SHA512, h[:], s)
			default:
				// ssh-rsa is RSA over SHA-1.
				return fmt.Errorf("signature format %q is not rsa-sha2-256 or rsa-sha2-512", format)
			}
		}
	default:
		return "", sshPublic{}, fmt.Errorf("SSH key type %q signs no commit here", typ)
	}
	return typ, pub, nil
}

// ecdsaParameters returns the curve of an ECDSA key type, its name in the
// key and the hash its signatures use.
func ecdsaParameters(typ string) (curve elliptic.Curve, name string, sum func([]byte) []byte) {
	switch typ {
	case typeP384:
		return elliptic.P384(), "nistp384", func(b []byte) []byte { h := sha512.Sum384(b); return h[:] }
	case typeP521:
		return elliptic.P521(), "nistp521", func(b []byte) []byte { h := sha512.Sum512(b); return h[:] }
	default:
		return elliptic.P256(), "nistp256", func(b []byte) []byte { h := sha256.Sum256(b); return h[:] }
	}
}

// securityKeyApplication reads the application a security key's public key
// ends with, nil for every other type.
func securityKeyApplication(typ string, w *wire) []byte {
	if typ != typeSKEd25519 && typ != typeSKP256 {
		return nil
	}
	return w.string()
}

// checkFormat checks a signature's format against its key's type.
func checkFormat(format, typ string) error {
	if format != typ {
		return fmt.Errorf("signature format %q is not %q", format, typ)
	}
	return nil
}

// signedMessage returns what the key signed, and checks that sig ends
// there: message itself, or, for a security key, the hash of its
// application, the flags and counter that end sig, and the hash of message.
// The flags must say that the key's owner was present.
func signedMessage(typ string, application []byte, sig *wire, message []byte) ([]byte, error) {
	if typ != typeSKEd25519 && typ != typeSKP256 {
		return message, sig.end()
	}
	tail := sig.take(5)
	if err := sig.end(); err != nil {
		return nil, err
	}
	if tail[0]&flagUserPresent == 0 {
		return nil, errors.New("the security key signed without its owner's touch")
	}
	app, msg := sha256.Sum256(application), sha256.Sum256(message)
	return bytes.Join([][]byte{app[:], tail, msg[:]}, nil), nil
}

// verifySSH returns the key of the ring that signed c, as ssh-keygen -Y
// verify checks it: an SSHSIG signature in the namespace git over the
// hash of the payload.
func (r *Keyring) verifySSH(c *Commit) (sshPublic, error) {
	block, rest := pem.Decode(c.signature)
	if block == nil || block.Type != "SSH SIGNATURE" || len(bytes.TrimSpace(rest)) != 0 {
		return sshPublic{}, errWire
	}
	w := &wire{b: block.Bytes}
	if string(w.take(len(sshsigMagic))) != sshsigMagic {
		return sshPublic{}, errWire
	}
	if v := w.uint32(); v != sshsigVersion {
		return sshPublic{}, fmt.Errorf("signature version %d is not %d", v, sshsigVersion)
	}
	blob, namespace, reserved, hash, sig := w.string(), w.string(), w.string(), w.string(), w.string()
	if err := w.end(); err != nil {
		return sshPublic{}, err
	}
	if string(namespace) != sshsigNamespace {
		return sshPublic{}, fmt.Errorf("signature namespace %q is not %q", namespace, sshsigNamespace)
	}
	pub, ok := r.ssh[string(blob)]
	if !ok {
		return sshPublic{}, fmt.Errorf("key %s is not registered", sshFingerprint(blob))
	}
	var sum []byte
	switch string(hash) {
	case "sha256":
		h := sha256.Sum256(c.payload)
		sum = h[:]
	case "sha512":
		h := sha512.Sum512(c.payload)
		sum = h[:]
	default:
		return sshPublic{}, fmt.Errorf("hash %q is not sha256 or sha512", hash)
	}
	message := []byte(sshsigMagic)
	for _, s := range [][]byte{namespace, reserved, hash, sum} {
		message = appendString(message, s)
	}
	sw := &wire{b: sig}
	format := string(sw.string())
	if sw.err != nil {
		return sshPublic{}, sw.err
	}
	return pub, pub.verify(format, sw, message)
}
