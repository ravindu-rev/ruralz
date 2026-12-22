// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"golang.org/x/crypto/ssh"
)

// The commits in testdata are Git's own, signed with GnuPG 2.4.4; the SSH
// signatures are built here with golang.org/x/crypto/ssh, an implementation
// of the SSH formats independent of the package's.

// unsigned is a commit object without a signature.
const unsigned = "tree 2e81171448eb9f2ee3821e3d447aa6b2fe3ddba1\n" +
	"parent fef5b7801475efae0a0659a95f95f46f55e51830\n" +
	"author Dana Author <dana@example.test> 1780301472 +0200\n" +
	"committer Robin Merger <robin@example.test> 1780305072 -0330\n" +
	"\nchange the file\n\nWith a body.\n"

// at is when the tests verify, after the fixtures' signatures.
func at() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }

// withSignature returns raw with sig as its gpgsig header.
func withSignature(raw, sig string) []byte {
	i := strings.Index(raw, "\n\n")
	return []byte(raw[:i+1] + "gpgsig " + strings.ReplaceAll(strings.TrimSuffix(sig, "\n"), "\n", "\n ") + "\n" + raw[i+1:])
}

// sshsig is an SSHSIG signature to build, each field settable by a test.
type sshsig struct {
	version                   uint32
	key                       ssh.PublicKey
	namespace, reserved, hash string
	sig                       []byte
}

// message returns what an SSHSIG signature over payload signs.
func (s sshsig) message(payload string) []byte {
	var sum []byte
	if s.hash == "sha256" {
		h := sha256.Sum256([]byte(payload))
		sum = h[:]
	} else {
		h := sha512.Sum512([]byte(payload))
		sum = h[:]
	}
	return append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Sum                       []byte
	}{s.namespace, s.reserved, s.hash, sum})...)
}

// armor returns the signature as ssh-keygen -Y sign writes it.
func (s sshsig) armor() string {
	b := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Version                   uint32
		Key                       []byte
		Namespace, Reserved, Hash string
		Sig                       []byte
	}{s.version, s.key.Marshal(), s.namespace, s.reserved, s.hash, s.sig})...)
	return string(pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: b}))
}

// signSSH returns raw signed with key over format, "" for the key's own.
func signSSH(t *testing.T, raw string, key crypto.Signer, hash, format string) []byte {
	t.Helper()
	signer, err := ssh.NewSignerFromSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	s := sshsig{version: 1, key: signer.PublicKey(), namespace: "git", hash: hash}
	var sig *ssh.Signature
	if as, ok := signer.(ssh.AlgorithmSigner); ok && format != "" {
		sig, err = as.SignWithAlgorithm(rand.Reader, s.message(raw), format)
	} else {
		sig, err = signer.Sign(rand.Reader, s.message(raw))
	}
	if err != nil {
		t.Fatal(err)
	}
	s.sig = ssh.Marshal(sig)
	return withSignature(raw, s.armor())
}

// authorizedKey returns the authorized_keys line of key.
func authorizedKey(t *testing.T, key crypto.PublicKey) string {
	t.Helper()
	pub, err := ssh.NewPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(pub))
}

// parse returns text's key.
func parse(t *testing.T, text string) Key {
	t.Helper()
	k, err := ParseKey(text)
	if err != nil {
		t.Fatalf("ParseKey(%.60q) = %v", text, err)
	}
	return k
}

// verify parses raw and verifies it against keys.
func verify(t *testing.T, raw []byte, keys ...Key) (Key, error) {
	t.Helper()
	c, err := ParseCommit(raw)
	if err != nil {
		t.Fatalf("ParseCommit = %v", err)
	}
	r, err := NewKeyring(keys, at)
	if err != nil {
		t.Fatal(err)
	}
	return r.Verify(c)
}

// keyPairs returns a signing key of every software type.
func keyPairs(t *testing.T) map[string]crypto.Signer {
	t.Helper()
	out := map[string]crypto.Signer{}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	out[typeEd25519] = ed
	for typ, curve := range map[string]elliptic.Curve{typeP256: elliptic.P256(), typeP384: elliptic.P384(), typeP521: elliptic.P521()} {
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		out[typ] = k
	}
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	out[typeRSA] = k
	return out
}

// TestSSH verifies a commit signed with every key type and both hashes
// against the right key among others, and refuses it once the commit, the
// signature or the registered keys differ.
func TestSSH(t *testing.T) {
	pairs := keyPairs(t)
	var all []Key
	byType := map[string]Key{}
	for typ, k := range pairs {
		byType[typ] = parse(t, "  "+strings.TrimSpace(authorizedKey(t, k.Public()))+" dana@laptop\n")
		all = append(all, byType[typ])
	}
	for typ, k := range pairs {
		formats := []string{""}
		if typ == typeRSA {
			formats = []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
		}
		for _, format := range formats {
			for _, hash := range []string{"sha256", "sha512"} {
				raw := signSSH(t, unsigned, k, hash, format)
				got, err := verify(t, raw, all...)
				if err != nil || got != byType[typ] {
					t.Errorf("%s %s %s: Verify = %+v, %v", typ, format, hash, got, err)
				}
				for name, tampered := range map[string][]byte{
					"another tree":    bytes.Replace(raw, []byte("tree 2e"), []byte("tree 3e"), 1),
					"another author":  bytes.Replace(raw, []byte("author Dana"), []byte("author Mallory"), 1),
					"another message": append(bytes.Clone(raw), '!'),
				} {
					if _, err := verify(t, tampered, all...); !errors.Is(err, ErrUnverified) {
						t.Errorf("%s: %s: Verify = %v, want ErrUnverified", typ, name, err)
					}
				}
			}
		}
		raw := signSSH(t, unsigned, k, "sha512", formats[0])
		var others []Key
		for other, key := range byType {
			if other != typ {
				others = append(others, key)
			}
		}
		if _, err := verify(t, raw, others...); !errors.Is(err, ErrUnverified) || !strings.Contains(err.Error(), "is not registered") {
			t.Errorf("%s without its key: Verify = %v, want ErrUnverified", typ, err)
		}
	}
}

// TestSSHSecurityKey verifies the signatures of FIDO security keys, which
// cover the application, the flags and the counter, and refuses one its
// owner did not touch the key for.
func TestSSHSecurityKey(t *testing.T) {
	pub, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := ec.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	const app = "ssh:"
	for typ, tt := range map[string]struct {
		blob []byte
		sign func(signed []byte) []byte
	}{
		typeSKEd25519: {
			ssh.Marshal(struct {
				Type string
				Key  []byte
				App  string
			}{typeSKEd25519, pub, app}),
			func(signed []byte) []byte { return ed25519.Sign(ed, signed) },
		},
		typeSKP256: {
			ssh.Marshal(struct {
				Type, Curve string
				Key         []byte
				App         string
			}{typeSKP256, "nistp256", point, app}),
			func(signed []byte) []byte {
				h := sha256.Sum256(signed)
				r, s, err := ecdsa.Sign(rand.Reader, ec, h[:])
				if err != nil {
					t.Fatal(err)
				}
				return ssh.Marshal(struct{ R, S *big.Int }{r, s})
			},
		},
	} {
		key, err := ssh.ParsePublicKey(tt.blob)
		if err != nil {
			t.Fatal(err)
		}
		registered := parse(t, string(ssh.MarshalAuthorizedKey(key)))
		for name, c := range map[string]struct {
			flags byte
			cut   bool
			want  string
		}{
			"touched":            {flags: 0x01},
			"touched and PIN":    {flags: 0x05},
			"not touched":        {flags: 0x04, want: "without its owner's touch"},
			"without its fields": {flags: 0x01, cut: true, want: "malformed SSH data"},
		} {
			s := sshsig{version: 1, key: key, namespace: "git", hash: "sha512"}
			tail := binary.BigEndian.AppendUint32([]byte{c.flags}, 7)
			a, m := sha256.Sum256([]byte(app)), sha256.Sum256(s.message(unsigned))
			s.sig = ssh.Marshal(struct {
				Format string
				Blob   []byte
			}{typ, tt.sign(bytes.Join([][]byte{a[:], tail, m[:]}, nil))})
			if !c.cut {
				s.sig = append(s.sig, tail...)
			}
			got, err := verify(t, withSignature(unsigned, s.armor()), registered)
			switch {
			case c.want == "" && (err != nil || got != registered):
				t.Errorf("%s %s: Verify = %+v, %v", typ, name, got, err)
			case c.want != "" && (!errors.Is(err, ErrUnverified) || !strings.Contains(err.Error(), c.want)):
				t.Errorf("%s %s: Verify = %v, want %q", typ, name, err, c.want)
			}
		}
	}
}

// TestSSHRefusals refuses a signature that is valid for something else: a
// file, another version or hash, RSA over SHA-1, or bytes that are no
// signature.
func TestSSHRefusals(t *testing.T) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromSigner(ed)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys := []Key{parse(t, authorizedKey(t, ed.Public())), parse(t, authorizedKey(t, rsaKey.Public()))}
	build := func(edit func(*sshsig)) []byte {
		s := sshsig{version: 1, key: signer.PublicKey(), namespace: "git", hash: "sha512"}
		edit(&s)
		sig, err := signer.Sign(rand.Reader, s.message(unsigned))
		if err != nil {
			t.Fatal(err)
		}
		if s.sig == nil {
			s.sig = ssh.Marshal(sig)
		}
		return withSignature(unsigned, s.armor())
	}
	if _, err := verify(t, build(func(*sshsig) {}), keys...); err != nil {
		t.Fatalf("the unedited signature: %v", err)
	}
	for name, tt := range map[string]struct {
		raw  []byte
		want string
	}{
		"made for a file":      {build(func(s *sshsig) { s.namespace = "file" }), `namespace "file"`},
		"another version":      {build(func(s *sshsig) { s.version = 2 }), "version 2"},
		"another hash":         {build(func(s *sshsig) { s.hash = "sha1" }), `hash "sha1"`},
		"another format":       {build(func(s *sshsig) { s.sig = ssh.Marshal(ssh.Signature{Format: "ssh-rsa", Blob: make([]byte, 64)}) }), `format "ssh-rsa"`},
		"an empty signature":   {build(func(s *sshsig) { s.sig = []byte{} }), "malformed"},
		"a short signature":    {build(func(s *sshsig) { s.sig = ssh.Marshal(ssh.Signature{Format: typeEd25519, Blob: []byte("x")}) }), "not the key's"},
		"RSA over SHA-1":       {signSSH(t, unsigned, rsaKey, "sha512", ssh.KeyAlgoRSA), `format "ssh-rsa"`},
		"no SSHSIG blob":       {withSignature(unsigned, "-----BEGIN SSH SIGNATURE-----\nAAAA\n-----END SSH SIGNATURE-----"), "malformed"},
		"data after the armor": {withSignature(unsigned, sshsig{version: 1, key: signer.PublicKey(), namespace: "git", hash: "sha512"}.armor()+"x"), "malformed"},
		"no armor":             {withSignature(unsigned, "-----BEGIN SSH SIGNATURE-----"), "malformed"},
		"an X.509 signature":   {withSignature(unsigned, "-----BEGIN SIGNED MESSAGE-----\nAAAA\n-----END SIGNED MESSAGE-----"), "neither an SSH nor an OpenPGP"},
	} {
		if _, err := verify(t, tt.raw, keys...); !errors.Is(err, ErrUnverified) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: Verify = %v, want ErrUnverified naming %q", name, err, tt.want)
		}
	}
	if _, err := verify(t, []byte(unsigned), keys...); !errors.Is(err, ErrUnsigned) {
		t.Errorf("an unsigned commit: %v, want ErrUnsigned", err)
	}
}

// fixture reads a testdata file.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // G304: a golden file under testdata.
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestOpenPGP verifies Git's own commits, signed by GnuPG with an Ed25519
// signing subkey and with an RSA primary key, and names the primary key.
func TestOpenPGP(t *testing.T) {
	dana, robin := parse(t, string(fixture(t, "openpgp-ed25519.asc"))), parse(t, string(fixture(t, "openpgp-rsa.asc")))
	if dana.Fingerprint != "E17DA11DB28EB7C1683A0E6746490F3C79074216" || dana.Kind != KindOpenPGP {
		t.Errorf("ParseKey = %+v", dana)
	}
	for name, want := range map[string]Key{"openpgp-ed25519.commit": dana, "openpgp-rsa.commit": robin} {
		raw := fixture(t, name)
		if got, err := verify(t, raw, dana, robin); err != nil || got != want {
			t.Errorf("%s: Verify = %+v, %v, want %s", name, got.Fingerprint, err, want.Fingerprint)
		}
		if _, err := verify(t, append(bytes.Clone(raw), '!'), dana, robin); !errors.Is(err, ErrUnverified) {
			t.Errorf("%s changed: Verify = %v, want ErrUnverified", name, err)
		}
	}
	if _, err := verify(t, fixture(t, "openpgp-ed25519.commit"), robin); !errors.Is(err, ErrUnverified) {
		t.Errorf("without the signer's key: Verify = %v, want ErrUnverified", err)
	}
	if _, err := verify(t, fixture(t, "openpgp-ed25519.commit")); !errors.Is(err, ErrUnverified) || !strings.Contains(err.Error(), "no OpenPGP key is registered") {
		t.Errorf("without any key: Verify = %v", err)
	}
}

// TestOpenPGPExpiry refuses a signature once its key has expired, by the
// ring's clock, and before the key was made.
func TestOpenPGPExpiry(t *testing.T) {
	made := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cfg := &packet.Config{Time: func() time.Time { return made }, KeyLifetimeSecs: 86400, Algorithm: packet.PubKeyAlgoEdDSA}
	e, err := openpgp.NewEntity("Dana Author", "", "dana@example.test", cfg)
	if err != nil {
		t.Fatal(err)
	}
	export := func(typ string, serialize func(*bytes.Buffer) error) string {
		var body, out bytes.Buffer
		if err := serialize(&body); err != nil {
			t.Fatal(err)
		}
		w, err := armor.Encode(&out, typ, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	private := export(openpgp.PrivateKeyType, func(b *bytes.Buffer) error { return e.SerializePrivate(b, cfg) })
	if _, err := ParseKey(private); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "private key") {
		t.Errorf("ParseKey of a private key = %v, want ErrKey", err)
	}
	key := parse(t, export(openpgp.PublicKeyType, func(b *bytes.Buffer) error { return e.Serialize(b) }))
	var sig bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sig, e, strings.NewReader(unsigned), cfg); err != nil {
		t.Fatal(err)
	}
	c, err := ParseCommit(withSignature(unsigned, sig.String()))
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		now time.Time
		ok  bool
	}{
		"while the key is valid": {made.Add(time.Hour), true},
		"after the key expired":  {made.Add(48 * time.Hour), false},
	} {
		r, err := NewKeyring([]Key{key}, func() time.Time { return tt.now })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Verify(c); (err == nil) != tt.ok {
			t.Errorf("%s: Verify = %v", name, err)
		}
	}
}

// TestParseKeyRefuses refuses every text that is not one public key of a
// supported type.
func TestParseKeyRefuses(t *testing.T) {
	small, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // G403: the weak key the test refuses.
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(authorizedKey(t, ed.Public()))
	block, err := ssh.MarshalPrivateKey(ed, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct{ in, want string }{
		"nothing":            {"", "want an SSH public key"},
		"a word":             {"ssh-ed25519", "want an SSH public key"},
		"not base64":         {"ssh-ed25519 !!!", "not TYPE BASE64"},
		"an option":          {`no-touch-required ` + line, "options are not taken"},
		"two lines":          {line + "\n" + line, "on one line"},
		"another type":       {strings.Replace(line, "ssh-ed25519", "ssh-rsa", 1), `of type "ssh-ed25519", not "ssh-rsa"`},
		"a truncated key":    {line[:len(line)-8], "malformed SSH data"},
		"a DSA key":          {"ssh-dss AAAAB3NzaC1kc3M=", `type "ssh-dss"`},
		"a short RSA key":    {authorizedKey(t, small.Public()), "2048 to 16384 bits"},
		"an SSH private key": {string(pem.EncodeToMemory(block)), "private key"},
		"two OpenPGP keys":   {string(fixture(t, "openpgp-rsa.asc")) + string(fixture(t, "openpgp-ed25519.asc")), "more than one block"},
		"broken armor":       {"-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nAAAA\n-----END PGP PUBLIC KEY BLOCK-----", ""},
		"a PGP signature":    {"-----BEGIN PGP SIGNATURE-----\n\nAAAA\n-----END PGP SIGNATURE-----", "expected public or private key block"},
		"too long":           {strings.Repeat("x", MaxKeyBytes+1), "more than"},
	} {
		if _, err := ParseKey(tt.in); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: ParseKey = %v, want ErrKey naming %q", name, err, tt.want)
		}
	}
	if _, err := NewKeyring([]Key{{Kind: "x509"}}, at); !errors.Is(err, ErrKey) {
		t.Errorf("NewKeyring of another kind = %v", err)
	}
}
