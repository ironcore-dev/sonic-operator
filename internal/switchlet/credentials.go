// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Files in the credential directory. Each is written atomically with mode
// 0600 and holds a private key, and for client.pem also the certificate
// issued for it. The keys are generated on the switch and never leave it.
const (
	// clientFile holds the switch's key and, once enrolled, its certificate.
	clientFile = "client.pem"
	// renewalFile holds the key of a renewal whose certificate has not
	// been collected yet.
	renewalFile = "renewal.pem"
	// enrollmentRequestFile holds the certificate request of client.pem's
	// key that enrollment sends. It holds no secret.
	enrollmentRequestFile = "enrollment.csr"
)

// Credentials is the switch's private key and client certificate in a
// directory only root can read.
type Credentials struct {
	dir string

	mu   sync.RWMutex
	key  crypto.Signer
	cert *tls.Certificate
	leaf *x509.Certificate
}

// OpenCredentials opens the credential directory and loads what it holds.
// The directory must exist and must not be accessible to group or others.
func OpenCredentials(dir string) (*Credentials, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the switchlet credential directory must be an absolute path")
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("switchlet credential directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("switchlet credential directory %s must be a directory with mode 0700", dir)
	}
	c := &Credentials{dir: dir}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

// load reads client.pem. A missing file leaves the store empty.
func (c *Credentials) load() error {
	data, err := readPrivate(filepath.Join(c.dir, clientFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	key, certs, err := decodeBundle(data)
	if err != nil {
		return fmt.Errorf("%s: %w", clientFile, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.key = key
	c.cert, c.leaf = nil, nil
	if len(certs) > 0 {
		cert, leaf, err := pairOf(key, certs)
		if err != nil {
			return fmt.Errorf("%s: %w", clientFile, err)
		}
		c.cert, c.leaf = cert, leaf
	}
	return nil
}

// Current returns the client certificate and its leaf, or nil.
func (c *Credentials) Current() (*tls.Certificate, *x509.Certificate) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cert, c.leaf
}

// Key returns the switch's key, generating and storing it on first use.
func (c *Credentials) Key() (crypto.Signer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != nil {
		return c.key, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	data, err := encodeBundle(key, nil)
	if err != nil {
		return nil, err
	}
	if err := writePrivate(filepath.Join(c.dir, clientFile), data); err != nil {
		return nil, err
	}
	c.key = key
	return key, nil
}

// Install stores certPEM, issued for the current key, as the client
// certificate. It refuses a certificate for another key or identity.
func (c *Credentials) Install(certPEM []byte, username string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == nil {
		return errors.New("no key")
	}
	return c.install(c.key, certPEM, username)
}

// Check returns the leaf of certPEM when Install would install it: issued
// for the current key and for username. It installs nothing.
func (c *Credentials) Check(certPEM []byte, username string) (*x509.Certificate, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.key == nil {
		return nil, errors.New("no key")
	}
	certs, err := decodeCerts(certPEM)
	if err != nil {
		return nil, err
	}
	_, leaf, err := pairOf(c.key, certs)
	if err != nil {
		return nil, err
	}
	return leaf, checkIdentity(leaf, username)
}

func (c *Credentials) install(key crypto.Signer, certPEM []byte, username string) error {
	certs, err := decodeCerts(certPEM)
	if err != nil {
		return err
	}
	cert, leaf, err := pairOf(key, certs)
	if err != nil {
		return err
	}
	if err := checkIdentity(leaf, username); err != nil {
		return err
	}
	data, err := encodeBundle(key, certs)
	if err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(c.dir, clientFile), data); err != nil {
		return err
	}
	c.key, c.cert, c.leaf = key, cert, leaf
	return nil
}

// RenewalKey returns the key of the pending renewal, generating and storing
// it when there is none. A renewal key that is already the key of
// client.pem is left over from an InstallRenewal that stopped before it
// removed renewal.pem: its renewal is complete, and a new key is generated,
// so that the issued request still under the renewal name is found stale
// instead of being collected again.
func (c *Credentials) RenewalKey() (crypto.Signer, error) {
	path := filepath.Join(c.dir, renewalFile)
	data, err := readPrivate(path)
	if err == nil {
		key, _, err := decodeBundle(data)
		if err == nil && !c.isCurrentKey(key) {
			return key, nil
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	data, err = encodeBundle(key, nil)
	if err != nil {
		return nil, err
	}
	if err := writePrivate(path, data); err != nil {
		return nil, err
	}
	return key, nil
}

// isCurrentKey reports whether key is the key of client.pem.
func (c *Credentials) isCurrentKey(key crypto.Signer) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	return ok && c.key != nil && pub.Equal(c.key.Public())
}

// InstallRenewal makes the renewal key and certPEM, issued for it, the
// switch's credentials, and drops the pending renewal.
func (c *Credentials) InstallRenewal(certPEM []byte, username string) error {
	key, err := c.RenewalKey()
	if err != nil {
		return err
	}
	c.mu.Lock()
	err = c.install(key, certPEM, username)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(c.dir, renewalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// DropRenewal forgets the pending renewal key.
func (c *Credentials) DropRenewal() error {
	if err := os.Remove(filepath.Join(c.dir, renewalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// EnrollmentRequest returns the certificate request of the switch's key for
// username that enrollment sends, generating the key if there is none. The
// request is created once and stored next to the key, so that every
// attempt sends the identical bytes, also after the agent restarts: ECDSA
// signatures are randomized, and the provisioning server accepts a redeemed
// join token again only with the identical request; any other request is
// an enrollment conflict. A stored request for another key or identity is
// replaced.
func (c *Credentials) EnrollmentRequest(username string) ([]byte, error) {
	key, err := c.Key()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(c.dir, enrollmentRequestFile)
	data, err := readPrivate(path)
	switch {
	case err == nil:
		if requestOf(data, key.Public(), username) {
			return data, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	data, err = CertificateRequest(key, username)
	if err != nil {
		return nil, err
	}
	if err := writePrivate(path, data); err != nil {
		return nil, err
	}
	return data, nil
}

// requestOf reports whether requestPEM is a validly signed request of pub
// for exactly the switch identity username.
func requestOf(requestPEM []byte, pub crypto.PublicKey, username string) bool {
	block, _ := pem.Decode(requestPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || req.CheckSignature() != nil {
		return false
	}
	p, ok := req.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	return ok && p.Equal(pub) && req.Subject.CommonName == username &&
		len(req.Subject.Organization) == 1 && req.Subject.Organization[0] == api.SwitchIdentityGroup
}

// CertificateRequest returns a PEM PKCS#10 request of key for the switch
// identity: CN=username, O=sonic-operator:switches and nothing else.
func CertificateRequest(key crypto.Signer, username string) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: username, Organization: []string{api.SwitchIdentityGroup}}}, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// RenewAt is when a certificate is renewed: two thirds into its validity,
// computed from the issued notBefore and notAfter. The signer backdates
// notBefore and may shorten the lifetime, so neither the request time nor
// the requested lifetime is used.
func RenewAt(leaf *x509.Certificate) time.Time {
	life := leaf.NotAfter.Sub(leaf.NotBefore)
	return leaf.NotBefore.Add(life * 2 / 3)
}

// Valid reports whether leaf is valid at now.
func Valid(leaf *x509.Certificate, now time.Time) bool {
	return leaf != nil && !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter)
}

// NotYetValid reports whether leaf becomes valid only after now. For a
// certificate just issued that means the switch's clock is behind the
// signer's, which backdates notBefore: it is clock skew, not expiry, and
// re-enrolling would only fetch the same certificate again.
func NotYetValid(leaf *x509.Certificate, now time.Time) bool {
	return leaf != nil && now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter)
}

// ErrClockBehind reports a certificate that is not valid yet by the
// switch's clock.
var ErrClockBehind = errors.New("the switch's clock is behind the certificate signer's")

// ClockBehind describes a certificate that is not valid yet at now.
func ClockBehind(leaf *x509.Certificate, now time.Time) error {
	return fmt.Errorf("%w: the client certificate is valid from %s, the switch's clock reads %s (%s behind). The certificate is kept and not requested again; synchronize the switch's clock (NTP)",
		ErrClockBehind, leaf.NotBefore.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), leaf.NotBefore.Sub(now).Round(time.Second))
}

// Expired reports whether there is no certificate or it expired at now.
func Expired(leaf *x509.Certificate, now time.Time) bool {
	return leaf == nil || !now.Before(leaf.NotAfter)
}

func checkIdentity(leaf *x509.Certificate, username string) error {
	if username != "" && leaf.Subject.CommonName != username {
		return fmt.Errorf("certificate is for %q, want %q", leaf.Subject.CommonName, username)
	}
	if len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != api.SwitchIdentityGroup {
		return fmt.Errorf("certificate organization %v, want [%s]", leaf.Subject.Organization, api.SwitchIdentityGroup)
	}
	return nil
}

func pairOf(key crypto.Signer, certs [][]byte) (*tls.Certificate, *x509.Certificate, error) {
	leaf, err := x509.ParseCertificate(certs[0])
	if err != nil {
		return nil, nil, err
	}
	pub, ok := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(key.Public()) {
		return nil, nil, errors.New("certificate was not issued for the switch's key")
	}
	return &tls.Certificate{Certificate: certs, PrivateKey: key, Leaf: leaf}, leaf, nil
}

func decodeCerts(data []byte) ([][]byte, error) {
	var out [][]byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			out = append(out, block.Bytes)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no PEM certificate")
	}
	return out, nil
}

func decodeBundle(data []byte) (crypto.Signer, [][]byte, error) {
	var key crypto.Signer
	var certs [][]byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		switch block.Type {
		case "PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY":
			k, err := parsePrivateKey(block)
			if err != nil {
				return nil, nil, err
			}
			key = k
		case "CERTIFICATE":
			certs = append(certs, block.Bytes)
		}
	}
	if key == nil {
		return nil, nil, errors.New("no private key")
	}
	return key, certs, nil
}

func parsePrivateKey(block *pem.Block) (crypto.Signer, error) {
	var k any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		k, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, errors.New("unsupported private key")
	}
	return s, nil
}

func encodeBundle(key crypto.Signer, certs [][]byte) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	_ = pem.Encode(&b, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for _, c := range certs {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c})
	}
	return b.Bytes(), nil
}

// readPrivate reads a regular file that only its owner can access.
func readPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a regular file with mode 0600", path)
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// writePrivate replaces path atomically and durably with a 0600 file.
func writePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
