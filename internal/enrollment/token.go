// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The join token Secret. It holds the SHA-256 of the token, never the token,
// together with what the token is bound to and whether it was redeemed.
const (
	TokenSecretType = corev1.SecretType("sonic.k8c.io/join-token")

	tokenSecretLabel = "sonic.k8c.io/join-token"

	keyTokenHash              = "tokenHash"
	keySerialNumber           = "serialNumber"
	keyMACAddress             = "macAddress"
	keyProvisioningGeneration = "provisioningGeneration"
	keyWindow                 = "window"
	keyExpiresAt              = "expiresAt"
	keyIssuedAt               = "issuedAt"
	keyRedeemedAt             = "redeemedAt"
	keyCSRHash                = "csrHash"
	keyCSRName                = "csrName"
	keySupersededTokenHashes  = "supersededTokenHashes"
	keySupersededPresentedAt  = "supersededPresentedAt"
	keyBindingMismatches      = "bindingMismatches"

	tokenBytes = 32

	// maxSupersededTokens bounds how often a token can be reissued within
	// one provisioning window. Every superseded token's hash is kept so that
	// its later use is recognized; beyond this many reissues no further token
	// is issued until a new window opens.
	maxSupersededTokens = 32

	// maxBindingMismatches is how often a genuine join token may be
	// presented with a serial number or MAC address that does not match the
	// Switch before the window's token is not redeemed any more. The switch
	// itself knows its serial number and MAC address; a mismatch means that
	// the spec is wrong, which no retry fixes, or that someone else holds
	// the token and guesses them.
	maxBindingMismatches = 5
)

// newToken returns a random join token and its hash.
func newToken() (token string, hash string, err error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generating join token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// tokenMatches compares a presented token with a stored hash in constant time.
func tokenMatches(presented, storedHash string) bool {
	stored, err := hex.DecodeString(storedHash)
	if err != nil || len(stored) != sha256.Size {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(sum[:], stored) == 1
}

// NormalizeMAC returns a MAC address in lower-case colon notation.
func NormalizeMAC(mac string) (string, error) {
	hw, err := net.ParseMAC(strings.TrimSpace(mac))
	if err != nil {
		return "", err
	}
	return hw.String(), nil
}

// tokenRecord is the decoded content of a join token Secret.
type tokenRecord struct {
	TokenHash              string
	SerialNumber           string
	MACAddress             string
	ProvisioningGeneration int64
	Window                 string
	ExpiresAt              time.Time
	IssuedAt               time.Time
	RedeemedAt             time.Time
	CSRHash                string
	CSRName                string
	// SupersededTokenHashes are the hashes of the tokens of this window that
	// a reissue replaced. Each of them was handed out by a ZTP response, so
	// presenting one means two parties fetched this switch's ZTP script.
	SupersededTokenHashes []string
	// SupersededPresentedAt is when a superseded token was first presented
	// before the window's token was redeemed. From then on the window's
	// token is not redeemed any more; a new window is needed.
	SupersededPresentedAt time.Time
	// BindingMismatches counts the presentations of a genuine token of this
	// window with a serial number or MAC address that does not match. It
	// survives a reissue within the window.
	BindingMismatches int
}

func (t *tokenRecord) redeemed() bool { return !t.RedeemedAt.IsZero() }

// superseded reports whether a presented token is one this window's
// reissues replaced.
func (t *tokenRecord) superseded(presented string) bool {
	found := false
	for _, h := range t.SupersededTokenHashes {
		// Compare every entry, so the time does not depend on the position.
		if tokenMatches(presented, h) {
			found = true
		}
	}
	return found
}

func decodeTokenSecret(s *corev1.Secret) (*tokenRecord, error) {
	if s.Type != TokenSecretType {
		return nil, fmt.Errorf("secret %s/%s has type %q, not %q", s.Namespace, s.Name, s.Type, TokenSecretType)
	}
	d := func(k string) string { return string(s.Data[k]) }
	gen, err := strconv.ParseInt(d(keyProvisioningGeneration), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: invalid %s: %w", s.Namespace, s.Name, keyProvisioningGeneration, err)
	}
	r := &tokenRecord{
		TokenHash: d(keyTokenHash), SerialNumber: d(keySerialNumber), MACAddress: d(keyMACAddress),
		ProvisioningGeneration: gen, Window: d(keyWindow), CSRHash: d(keyCSRHash), CSRName: d(keyCSRName),
	}
	if v := d(keySupersededTokenHashes); v != "" {
		r.SupersededTokenHashes = strings.Split(v, "\n")
	}
	if v := d(keyBindingMismatches); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("secret %s/%s: invalid %s %q", s.Namespace, s.Name, keyBindingMismatches, v)
		}
		r.BindingMismatches = n
	}
	for key, dst := range map[string]*time.Time{
		keyExpiresAt: &r.ExpiresAt, keyIssuedAt: &r.IssuedAt, keyRedeemedAt: &r.RedeemedAt,
		keySupersededPresentedAt: &r.SupersededPresentedAt,
	} {
		if d(key) == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, d(key))
		if err != nil {
			return nil, fmt.Errorf("secret %s/%s: invalid %s: %w", s.Namespace, s.Name, key, err)
		}
		*dst = t
	}
	return r, nil
}

func encodeTokenSecret(s *corev1.Secret, r *tokenRecord) {
	ts := func(t time.Time) []byte {
		if t.IsZero() {
			return nil
		}
		return []byte(t.UTC().Format(time.RFC3339Nano))
	}
	s.Type = TokenSecretType
	s.Data = map[string][]byte{
		keyTokenHash:              []byte(r.TokenHash),
		keySerialNumber:           []byte(r.SerialNumber),
		keyMACAddress:             []byte(r.MACAddress),
		keyProvisioningGeneration: []byte(strconv.FormatInt(r.ProvisioningGeneration, 10)),
		keyWindow:                 []byte(r.Window),
		keyExpiresAt:              ts(r.ExpiresAt),
		keyIssuedAt:               ts(r.IssuedAt),
	}
	if len(r.SupersededTokenHashes) > 0 {
		s.Data[keySupersededTokenHashes] = []byte(strings.Join(r.SupersededTokenHashes, "\n"))
	}
	if !r.SupersededPresentedAt.IsZero() {
		s.Data[keySupersededPresentedAt] = ts(r.SupersededPresentedAt)
	}
	if r.BindingMismatches > 0 {
		s.Data[keyBindingMismatches] = []byte(strconv.Itoa(r.BindingMismatches))
	}
	if r.redeemed() {
		s.Data[keyRedeemedAt] = ts(r.RedeemedAt)
		s.Data[keyCSRHash] = []byte(r.CSRHash)
		s.Data[keyCSRName] = []byte(r.CSRName)
	}
}

// newTokenSecret returns the join token Secret skeleton for a switch, owned
// by the Switch so that it is garbage collected with it.
func newTokenSecret(namespace string, sw *api.Switch) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      sw.Name,
		Labels:    map[string]string{tokenSecretLabel: "true", "app.kubernetes.io/managed-by": "sonic-operator"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: sw.Name, UID: sw.UID,
		}},
	}}
}

// IsTokenSecret reports whether a Secret is a join token Secret of the switch.
func IsTokenSecret(s *corev1.Secret, sw *api.Switch) bool {
	if s.Type != TokenSecretType || s.Labels[tokenSecretLabel] != "true" {
		return false
	}
	for _, o := range s.OwnerReferences {
		if o.Kind == "Switch" && o.APIVersion == api.GroupVersion.String() && o.UID == sw.UID {
			return true
		}
	}
	return false
}

// IsEarlierSwitchTokenSecret reports whether a Secret is the join token
// Secret of an earlier Switch object with the same name: it carries the
// join token type and label and is owned by a Switch of that name with
// another UID. Switches are cluster-scoped, so that Switch was deleted; its
// Secret waits for garbage collection, or was orphaned. It is never reused
// for the current Switch.
func IsEarlierSwitchTokenSecret(s *corev1.Secret, sw *api.Switch) bool {
	if s.Type != TokenSecretType || s.Labels[tokenSecretLabel] != "true" || IsTokenSecret(s, sw) {
		return false
	}
	for _, o := range s.OwnerReferences {
		if o.Kind == "Switch" && o.APIVersion == api.GroupVersion.String() && o.Name == sw.Name && o.UID != sw.UID {
			return true
		}
	}
	return false
}

// TokenSecretWindow returns the window a join token Secret was issued for.
func TokenSecretWindow(s *corev1.Secret) string {
	return string(s.Data[keyWindow])
}

// TokenSecretWindowRecord returns the window a join token Secret was issued
// for: the provisioning generation, reopenWindow value and opening time from
// its window key, and the expiry status reported when the token was issued.
// Only the manager writes these Secrets, so the record shows that a window
// was opened for that spec even after the Switch's window annotation and
// status were lost or rewritten.
func TokenSecretWindowRecord(s *corev1.Secret) (WindowRecord, bool) {
	parts := strings.SplitN(TokenSecretWindow(s), "/", 3)
	if len(parts) != 3 {
		return WindowRecord{}, false
	}
	gen, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || gen <= 0 {
		return WindowRecord{}, false
	}
	opened, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return WindowRecord{}, false
	}
	r, err := decodeTokenSecret(s)
	if err != nil || r.ProvisioningGeneration != gen || r.ExpiresAt.IsZero() {
		return WindowRecord{}, false
	}
	return WindowRecord{
		ProvisioningGeneration: gen, ReopenWindow: parts[2],
		OpenedAt: time.Unix(opened, 0).UTC(), ExpiresAt: r.ExpiresAt.UTC(),
	}, true
}
