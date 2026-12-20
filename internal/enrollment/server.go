// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The provisioning server issues and redeems join tokens and creates
// CertificateSigningRequests. It needs create and get on
// certificatesigningrequests and nothing on their approval subresource or on
// signers; enrollment_rbac_test.go guards that.
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;create
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Paths of the enrollment endpoint on the provisioning server.
const (
	EnrollPath      = "/enroll"
	CertificatePath = "/enroll/certificate/"
)

const maxRequestBytes = 64 << 10

// Rejection reasons, used as the metric label and in events.
const (
	ReasonUnknownSwitch   = "UnknownSwitch"
	ReasonNotEnrolling    = "NotEnrolling"
	ReasonWindowClosed    = "WindowClosed"
	ReasonWindowNotOpen   = "WindowNotOpen"
	ReasonNoToken         = "NoToken"
	ReasonInvalidToken    = "InvalidToken"
	ReasonBindingMismatch = "BindingMismatch"
	ReasonInvalidRequest  = "InvalidRequest"
	ReasonConflict        = "EnrollmentConflict"
	ReasonAlreadyRedeemed = "AlreadyRedeemed"
	ReasonMissingIdentity = "MissingIdentity"
	ReasonTooManyTokens   = "TooManyTokens"
	ReasonRateLimited     = "RateLimited"
	// ReasonTokenSecretConflict: a Secret under the switch's join token
	// name exists that the manager did not create for any Switch.
	ReasonTokenSecretConflict = "TokenSecretConflict"
)

// eventInterval is how often the same event is raised at most per switch.
// Refused requests are counted in the metrics one by one; an event per
// refusal would let any client flood the Switch's events.
const eventInterval = time.Minute

var (
	enrollmentConflicts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sonic_enrollment_conflicts_total",
		Help: "Evidence that a second party holds a join token of a switch's provisioning window, per switch: a redeemed token presented with a different request, a superseded token presented, or a token requested after redemption.",
	}, []string{"switch"})
	enrollmentRejections = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sonic_enrollment_rejections_total",
		Help: "Join token issue and redemption requests the provisioning server refused, by reason.",
	}, []string{"reason"})
	enrollmentRequests = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sonic_enrollment_csrs_created_total",
		Help: "CertificateSigningRequests created for redeemed join tokens.",
	})
)

func init() {
	metrics.Registry.MustRegister(enrollmentConflicts, enrollmentRejections, enrollmentRequests)
}

// Error is an enrollment failure with the HTTP status it is answered with.
type Error struct {
	Status int
	Reason string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// HTTPStatus returns the HTTP status code for the error.
func (e *Error) HTTPStatus() int { return e.Status }

// WindowSpent reports whether the refusal means that the switch's current
// provisioning window will issue no further token: it closed, its token was
// redeemed, or it ran out of reissues. Only a new window (a spec change)
// changes that, so the ZTP script is served without the bootstrap instead
// of being withheld. A window that is not open yet is not spent.
func (e *Error) WindowSpent() bool {
	switch e.Reason {
	case ReasonWindowClosed, ReasonAlreadyRedeemed, ReasonTooManyTokens:
		return true
	}
	return false
}

func refuse(status int, reason, format string, args ...any) *Error {
	enrollmentRejections.WithLabelValues(reason).Inc()
	return &Error{Status: status, Reason: reason, Msg: fmt.Sprintf(format, args...)}
}

// CSRCreator is all the access the enrollment endpoint has to
// CertificateSigningRequests. It deliberately has no way to update a request
// or its approval.
type CSRCreator interface {
	Create(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error
	Get(ctx context.Context, name string) (*certificatesv1.CertificateSigningRequest, error)
}

// csrCreator creates through the client and reads through an uncached
// reader: the provisioning server holds get on CSRs, not list or watch, so
// a cached read would wait for an informer that can never sync.
type csrCreator struct {
	c client.Client
	r client.Reader
}

func (c csrCreator) Create(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	return c.c.Create(ctx, csr)
}

func (c csrCreator) Get(ctx context.Context, name string) (*certificatesv1.CertificateSigningRequest, error) {
	csr := &certificatesv1.CertificateSigningRequest{}
	return csr, c.r.Get(ctx, client.ObjectKey{Name: name}, csr)
}

// secretWriter writes join token Secrets in one namespace only.
type secretWriter struct {
	c         client.Client
	namespace string
}

func (w secretWriter) Create(ctx context.Context, s *corev1.Secret) error {
	if s.Namespace != w.namespace {
		return fmt.Errorf("refusing to write Secret outside %s", w.namespace)
	}
	return w.c.Create(ctx, s)
}

func (w secretWriter) Update(ctx context.Context, s *corev1.Secret) error {
	if s.Namespace != w.namespace {
		return fmt.Errorf("refusing to write Secret outside %s", w.namespace)
	}
	return w.c.Update(ctx, s)
}

// DeleteExact deletes exactly the Secret that was read.
func (w secretWriter) DeleteExact(ctx context.Context, s *corev1.Secret) error {
	if s.Namespace != w.namespace {
		return fmt.Errorf("refusing to delete Secret outside %s", w.namespace)
	}
	uid, rv := s.UID, s.ResourceVersion
	return client.IgnoreNotFound(w.c.Delete(ctx, s, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
}

// Server issues join tokens for generated ZTP scripts and redeems them at
// the enrollment endpoint.
type Server struct {
	reader    client.Reader
	secrets   secretWriter
	status    client.SubResourceWriter
	csrs      CSRCreator
	recorder  events.EventRecorder
	namespace string
	requester string
	lifetime  time.Duration
	now       func() time.Time
	limiter   *limiter

	eventsMu   sync.Mutex
	lastEvents map[eventKey]time.Time
}

type eventKey struct {
	uid    string
	reason string
}

// Options configures a Server.
type Options struct {
	// Namespace holds the join token Secrets. Defaults to DefaultNamespace.
	Namespace string
	// Recorder emits events on Switches. Optional.
	Recorder events.EventRecorder
	// Requester is the provisioning server's own user name, which
	// kube-apiserver records as spec.username of every request it creates.
	// Requests by anyone else are never answered as a switch's.
	Requester string
	// RateLimit bounds the requests the enrollment endpoints accept.
	RateLimit RateLimit
	// CertificateLifetime is the lifetime enrollment requests ask for.
	// Zero means CertificateLifetime. Renewals ask for the lifetime of the
	// certificate they replace, so this sets the lifetime of a switch's
	// certificates from enrollment on. Check it with
	// ValidateCertificateLifetime.
	CertificateLifetime time.Duration
	// Now overrides the clock in tests.
	Now func() time.Time
}

// NewServer returns a Server. Reads go through reader, which should be
// uncached; writes go through c, but only through the narrow wrappers above.
func NewServer(c client.Client, reader client.Reader, o Options) *Server {
	ns := o.Namespace
	if ns == "" {
		ns = DefaultNamespace
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	lifetime := o.CertificateLifetime
	if lifetime == 0 {
		lifetime = CertificateLifetime
	}
	return &Server{
		reader: reader, secrets: secretWriter{c: c, namespace: ns}, status: c.Status(),
		csrs: csrCreator{c: c, r: reader}, recorder: o.Recorder, namespace: ns, requester: o.Requester, lifetime: lifetime, now: now,
		limiter: newLimiter(o.RateLimit, now), lastEvents: map[eventKey]time.Time{},
	}
}

// Register adds the enrollment endpoint to the provisioning server's mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+EnrollPath, s.limiter.limit(s.serveEnroll))
	mux.HandleFunc("GET "+CertificatePath+"{name}", s.limiter.limit(s.serveCertificate))
}

// Limit wraps another handler of the provisioning server, the generated
// /ztp, with the rate limit of the enrollment endpoints. A client's requests
// to all of them count against the same limits.
func (s *Server) Limit(h http.Handler) http.Handler {
	return s.limiter.limit(h.ServeHTTP)
}

// event raises an event on the Switch, at most once per eventInterval for
// the same Switch and reason.
func (s *Server) event(sw *api.Switch, eventType, reason, action, note string, args ...any) {
	if s.recorder == nil {
		return
	}
	now := s.now()
	key := eventKey{uid: string(sw.UID), reason: reason}
	s.eventsMu.Lock()
	if last, ok := s.lastEvents[key]; ok && now.Sub(last) < eventInterval {
		s.eventsMu.Unlock()
		return
	}
	if len(s.lastEvents) > maxRateSources {
		for k, t := range s.lastEvents {
			if now.Sub(t) >= eventInterval {
				delete(s.lastEvents, k)
			}
		}
	}
	s.lastEvents[key] = now
	s.eventsMu.Unlock()
	s.recorder.Eventf(sw, nil, eventType, reason, action, note, args...)
}

// identityBinding returns the normalized serial and MAC a switch's tokens
// are bound to.
func identityBinding(sw *api.Switch) (serial, mac string, err error) {
	if sw.UID == "" {
		return "", "", fmt.Errorf("switch %q has no UID", sw.Name)
	}
	// Admission rejects such a Switch; this also covers a CRD without the rule.
	if id := api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration); len(id) > api.SwitchIdentityMaxLength {
		return "", "", fmt.Errorf("switch identity %s is longer than the %d characters of a certificate common name; shorten the Switch name", id, api.SwitchIdentityMaxLength)
	}
	serial = strings.TrimSpace(sw.Spec.SerialNumber)
	if serial == "" {
		return "", "", fmt.Errorf("switch %q has no spec.serialNumber", sw.Name)
	}
	mac, err = NormalizeMAC(sw.Spec.MacAddress)
	if err != nil {
		return "", "", fmt.Errorf("switch %q has no valid spec.macAddress: %w", sw.Name, err)
	}
	return serial, mac, nil
}

// errEarlierSwitchToken marks the join token Secret of an earlier Switch of
// the same name.
var errEarlierSwitchToken = errors.New("join token Secret of an earlier Switch object")

func (s *Server) getTokenSecret(ctx context.Context, sw *api.Switch) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: sw.Name}, secret); err != nil {
		return nil, err
	}
	if IsEarlierSwitchTokenSecret(secret, sw) {
		return secret, errEarlierSwitchToken
	}
	if !IsTokenSecret(secret, sw) {
		s.event(sw, corev1.EventTypeWarning, ReasonTokenSecretConflict, "IssueJoinToken",
			"Secret %s/%s exists but is not a join token Secret the manager created for this or an earlier Switch; it is left alone and the switch cannot enroll until it is removed",
			s.namespace, sw.Name)
		return nil, refuse(http.StatusConflict, ReasonTokenSecretConflict,
			"secret %s/%s exists but is not this switch's join token; refusing to use it", s.namespace, sw.Name)
	}
	return secret, nil
}

// InjectsControlKubeconfig reports whether the switch's ZTP script carries
// the control kubeconfig. Such a script is never served without a join
// token: a spent window must not start handing out a credential it used to
// withhold.
func InjectsControlKubeconfig(sw *api.Switch) bool {
	for _, c := range sw.Spec.Containers {
		if c.InjectControlKubeconfig {
			return true
		}
	}
	return false
}

// IssueToken mints a join token for a switch whose provisioning window is
// open, stores its hash and returns the token. Each call replaces a token
// that was not redeemed yet, so that a ZTP retry works; the reissue is
// reported as an event, and the replaced token's hash is kept for the rest of
// the window so that its later use is reported as EnrollmentConflict. Once
// the window's token is redeemed, no further token is issued until a new
// window opens, and asking for one is reported as EnrollmentConflict too:
// either the switch reran ZTP after it enrolled, or someone else fetched its
// ZTP script.
func (s *Server) IssueToken(ctx context.Context, sw *api.Switch) (string, error) {
	if sw.Spec.ProvisioningGeneration <= 0 {
		return "", refuse(http.StatusForbidden, ReasonNotEnrolling, "switch %q does not enroll (spec.provisioningGeneration is 0)", sw.Name)
	}
	now := s.now()
	if !WindowCurrent(sw) {
		// The enrollment controller has not opened the window for the
		// current spec yet; the switch should retry.
		return "", refuse(http.StatusServiceUnavailable, ReasonWindowNotOpen, "provisioning window of switch %q is not open yet; retry", sw.Name)
	}
	if !WindowOpen(sw, now) {
		served := "Served the ZTP script without a join token"
		if InjectsControlKubeconfig(sw) {
			served = "Refused the ZTP script with 403 Forbidden: it injects the control kubeconfig and is never served without a join token"
		}
		s.event(sw, corev1.EventTypeWarning, "JoinTokenRefused", "IssueJoinToken",
			"%s: the provisioning window closed at %s. Set spec.enrollment.reopenWindow to a new value (same identity) or bump spec.provisioningGeneration (new identity), then rerun ZTP on the switch",
			served, sw.Status.Enrollment.WindowExpiresAt.UTC().Format(time.RFC3339))
		return "", refuse(http.StatusForbidden, ReasonWindowClosed, "provisioning window of switch %q has closed; bump spec.provisioningGeneration or set spec.enrollment.reopenWindow to open a new one", sw.Name)
	}
	serial, mac, err := identityBinding(sw)
	if err != nil {
		return "", refuse(http.StatusForbidden, ReasonMissingIdentity, "%s", err)
	}

	window := WindowKey(sw)
	// The caller's read of the Switch may predate a newer window. A token
	// is stored only for the window the Switch reports now.
	if err := s.checkWindowUnchanged(ctx, sw, window); err != nil {
		return "", err
	}

	token, hash, err := newToken()
	if err != nil {
		return "", err
	}
	record := &tokenRecord{
		TokenHash: hash, SerialNumber: serial, MACAddress: mac,
		ProvisioningGeneration: sw.Spec.ProvisioningGeneration, Window: window,
		ExpiresAt: sw.Status.Enrollment.WindowExpiresAt.Time, IssuedAt: now,
	}

	reissue := false
	var written *corev1.Secret
	existing, err := s.getTokenSecret(ctx, sw)
	if errors.Is(err, errEarlierSwitchToken) {
		// Left over from an earlier Switch of the same name: never reused,
		// replaced by this Switch's. The delete is conditional on the
		// version read.
		s.event(sw, corev1.EventTypeNormal, "JoinTokenSecretReplaced", "IssueJoinToken",
			"Replaced the join token Secret of an earlier Switch object named %s", sw.Name)
		if err := s.secrets.DeleteExact(ctx, existing); err != nil {
			return "", fmt.Errorf("removing the join token Secret of an earlier Switch %q: %w", sw.Name, err)
		}
		existing, err = nil, apierrors.NewNotFound(corev1.Resource("secrets"), sw.Name)
	}
	switch {
	case apierrors.IsNotFound(err):
		secret := newTokenSecret(s.namespace, sw)
		encodeTokenSecret(secret, record)
		if err := s.secrets.Create(ctx, secret); err != nil {
			return "", fmt.Errorf("storing join token of switch %q: %w", sw.Name, err)
		}
		written = secret
	case err != nil:
		return "", err
	default:
		if TokenSecretWindow(existing) != window && !tokenSecretOlderThan(existing, sw.Status.Enrollment.WindowOpenedAt.Time) {
			// The Secret belongs to a window that opened no earlier than
			// the one this read of the Switch reports: the read is stale.
			return "", refuse(http.StatusServiceUnavailable, ReasonWindowNotOpen, "provisioning window of switch %q changed; retry", sw.Name)
		}
		if TokenSecretWindow(existing) == window {
			old, err := decodeTokenSecret(existing)
			if err != nil {
				return "", err
			}
			if old.redeemed() {
				s.event(sw, corev1.EventTypeWarning, "JoinTokenRefused", "IssueJoinToken",
					"Refused to serve another join token: this provisioning window's token was already redeemed")
				s.reportConflict(ctx, sw, window, conflictIssueAfterRedemption)
				return "", refuse(http.StatusConflict, ReasonAlreadyRedeemed, "the join token of switch %q was already redeemed in this provisioning window", sw.Name)
			}
			if len(old.SupersededTokenHashes) >= maxSupersededTokens {
				s.event(sw, corev1.EventTypeWarning, "JoinTokenRefused", "IssueJoinToken",
					"Refused to serve another join token: %d tokens of this provisioning window were already replaced; open a new window", len(old.SupersededTokenHashes))
				return "", refuse(http.StatusForbidden, ReasonTooManyTokens, "too many join tokens were issued for switch %q in this provisioning window; bump spec.provisioningGeneration or set spec.enrollment.reopenWindow to open a new one", sw.Name)
			}
			record.SupersededTokenHashes = append(old.SupersededTokenHashes, old.TokenHash)
			record.SupersededPresentedAt = old.SupersededPresentedAt
			record.BindingMismatches = old.BindingMismatches
			reissue = true
		}
		encodeTokenSecret(existing, record)
		// The resourceVersion read above makes this fail if a redemption
		// raced with us, so a redeemed token is never overwritten.
		if err := s.secrets.Update(ctx, existing); err != nil {
			return "", fmt.Errorf("storing join token of switch %q: %w", sw.Name, err)
		}
		written = existing
	}
	// The enrollment controller writes a new window's status before it
	// deletes the earlier window's Secret. If a new window opened between
	// the check above and the write, the Secret written here is the earlier
	// window's: it is removed again and no token is handed out.
	if err := s.checkWindowUnchanged(ctx, sw, window); err != nil {
		if delErr := s.secrets.DeleteExact(ctx, written); delErr != nil {
			slog.Error("removing a join token Secret written for a replaced window", "switch", sw.Name, "err", delErr)
		}
		return "", err
	}

	if reissue {
		s.event(sw, corev1.EventTypeWarning, "JoinTokenReissued", "IssueJoinToken",
			"A new join token replaced the unredeemed one of this provisioning window; the earlier ZTP response can no longer enroll")
	} else {
		s.event(sw, corev1.EventTypeNormal, "JoinTokenIssued", "IssueJoinToken", "Issued a join token for provisioning generation %d", sw.Spec.ProvisioningGeneration)
	}
	s.updateStatus(ctx, sw.Name, window, func(st *api.SwitchStatus) {
		st.Enrollment.TokenIssuedAt = &metav1.Time{Time: now}
	})
	return token, nil
}

// checkWindowUnchanged reads the Switch again and refuses, for a retry, if
// it no longer reports the given window as current.
func (s *Server) checkWindowUnchanged(ctx context.Context, sw *api.Switch, window string) error {
	fresh := &api.Switch{}
	if err := s.reader.Get(ctx, client.ObjectKey{Name: sw.Name}, fresh); err != nil {
		return err
	}
	if fresh.UID != sw.UID || fresh.Spec.ProvisioningGeneration != sw.Spec.ProvisioningGeneration ||
		!WindowCurrent(fresh) || WindowKey(fresh) != window {
		return refuse(http.StatusServiceUnavailable, ReasonWindowNotOpen, "provisioning window of switch %q changed; retry", sw.Name)
	}
	return nil
}

// tokenSecretOlderThan reports whether a join token Secret was issued for a
// window that opened before opened. A Secret whose window cannot be read is
// treated as older: it is the manager's own and is replaced.
func tokenSecretOlderThan(secret *corev1.Secret, opened time.Time) bool {
	w, ok := TokenSecretWindowRecord(secret)
	return !ok || w.OpenedAt.Before(opened.Truncate(time.Second))
}

// EnrollRequest is the body of POST /enroll.
type EnrollRequest struct {
	// Switch is the name of the Switch object.
	Switch string `json:"switch"`
	// Token is the join token from the bootstrap.
	Token string `json:"token"`
	// SerialNumber and MACAddress are read from the switch hardware.
	SerialNumber string `json:"serialNumber"`
	MACAddress   string `json:"macAddress"`
	// CertificateSigningRequest is a PEM PKCS#10 request for
	// CN=switch:<name>:<tag>:<provisioningGeneration> (the Username of the
	// bootstrap), O=sonic-operator:switches.
	CertificateSigningRequest string `json:"certificateSigningRequest"`
}

// EnrollResponse is the answer to a successful POST /enroll.
type EnrollResponse struct {
	// CertificateSigningRequestName names the created request. The signed
	// certificate is served at GET /enroll/certificate/<name>.
	CertificateSigningRequestName string `json:"certificateSigningRequestName"`
	// Username is the identity the certificate will carry.
	Username string `json:"username"`
	// Approval is Automatic or Manual.
	Approval api.EnrollmentApproval `json:"approval"`
}

// CertificateResponse is the answer to GET /enroll/certificate/<name>.
type CertificateResponse struct {
	// Status is Pending, Issued, Denied or Failed.
	Status string `json:"status"`
	// Certificate is the PEM certificate chain once issued.
	Certificate string `json:"certificate,omitempty"`
	// Message explains Denied and Failed.
	Message string `json:"message,omitempty"`
}

func (s *Server) serveEnroll(w http.ResponseWriter, r *http.Request) {
	var req EnrollRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(body) > maxRequestBytes {
		writeError(w, refuse(http.StatusBadRequest, ReasonInvalidRequest, "request body is unreadable or too large"))
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, refuse(http.StatusBadRequest, ReasonInvalidRequest, "request body is not valid JSON"))
		return
	}
	resp, status, err := s.Redeem(r.Context(), &req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, resp)
}

// windowToken returns the join token Secret of the switch's current window
// and its record, or refuses with ReasonNoToken.
func (s *Server) windowToken(ctx context.Context, sw *api.Switch, refused string) (*corev1.Secret, *tokenRecord, error) {
	secret, err := s.getTokenSecret(ctx, sw)
	var refusal *Error
	if apierrors.IsNotFound(err) || errors.Is(err, errEarlierSwitchToken) || errors.As(err, &refusal) {
		return nil, nil, refuse(http.StatusForbidden, ReasonNoToken, "%s", refused)
	}
	if err != nil {
		return nil, nil, err
	}
	record, err := decodeTokenSecret(secret)
	if err != nil {
		return nil, nil, err
	}
	if record.Window != WindowKey(sw) || record.ProvisioningGeneration != sw.Spec.ProvisioningGeneration {
		return nil, nil, refuse(http.StatusForbidden, ReasonNoToken, "%s", refused)
	}
	return secret, record, nil
}

// Redeem validates a join token and creates the switch's
// CertificateSigningRequest. Every token can be redeemed once. Presenting a
// redeemed token again with a different request is refused and reported as
// EnrollmentConflict on the Switch, with an event and a metric. Retrying the
// identical request returns the same CertificateSigningRequest.
func (s *Server) Redeem(ctx context.Context, req *EnrollRequest) (*EnrollResponse, int, error) {
	// Never tell an unauthenticated caller more than "refused" about which
	// part failed; details go to the events and logs.
	const refused = "enrollment refused"
	if req.Switch == "" || req.Token == "" {
		return nil, 0, refuse(http.StatusBadRequest, ReasonInvalidRequest, "switch and token are required")
	}
	sw := &api.Switch{}
	if err := s.reader.Get(ctx, client.ObjectKey{Name: req.Switch}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, 0, refuse(http.StatusForbidden, ReasonUnknownSwitch, refused)
		}
		return nil, 0, err
	}
	if sw.Spec.ProvisioningGeneration <= 0 || !WindowCurrent(sw) {
		return nil, 0, refuse(http.StatusForbidden, ReasonNotEnrolling, refused)
	}
	secret, record, err := s.windowToken(ctx, sw, refused)
	if err != nil {
		return nil, 0, err
	}
	window := WindowKey(sw)
	if !tokenMatches(req.Token, record.TokenHash) {
		if record.superseded(req.Token) {
			// A token this window's ZTP handed out and a later ZTP response
			// replaced. A switch uses the token of its latest ZTP run, so a
			// second party fetched this switch's ZTP script. Before
			// redemption this also blocks the window's current token.
			if !record.redeemed() {
				if err := s.markSupersededPresented(ctx, sw, window); err != nil {
					return nil, 0, err
				}
			}
			s.reportConflict(ctx, sw, window, conflictSupersededToken)
			return nil, 0, refuse(http.StatusConflict, ReasonConflict, "the join token of switch %q was replaced by a later ZTP response", sw.Name)
		}
		s.event(sw, corev1.EventTypeWarning, "EnrollmentRejected", "RedeemJoinToken", "Refused an enrollment request with an invalid join token")
		return nil, 0, refuse(http.StatusForbidden, ReasonInvalidToken, refused)
	}

	// The token is genuine from here on.
	der, csrErr := parseSwitchCSR(req.CertificateSigningRequest, api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration))
	if record.redeemed() {
		if csrErr == nil && csrHash(der) == record.CSRHash {
			return s.ensureCSR(ctx, sw, record.CSRName, der)
		}
		s.reportConflict(ctx, sw, window, conflictRedeemedTwice)
		return nil, 0, refuse(http.StatusConflict, ReasonConflict, "the join token of switch %q was already redeemed", sw.Name)
	}
	if !record.SupersededPresentedAt.IsZero() {
		// Two parties hold tokens of this window; neither is trusted.
		s.reportConflict(ctx, sw, window, conflictSupersededToken)
		return nil, 0, refuse(http.StatusConflict, ReasonConflict, "a replaced join token of switch %q was presented in this provisioning window; open a new window", sw.Name)
	}
	if record.BindingMismatches >= maxBindingMismatches {
		s.reportConflict(ctx, sw, window, conflictBindingMismatch)
		return nil, 0, refuse(http.StatusConflict, ReasonConflict,
			"the join token of switch %q was presented with a serial number or MAC address that does not match too often; open a new window", sw.Name)
	}
	if !WindowOpen(sw, s.now()) || !s.now().Before(record.ExpiresAt) {
		return nil, 0, refuse(http.StatusForbidden, ReasonWindowClosed, refused)
	}
	mac, macErr := NormalizeMAC(req.MACAddress)
	if macErr != nil || mac != record.MACAddress || strings.TrimSpace(req.SerialNumber) != record.SerialNumber {
		// Counted, so that whoever holds the token cannot guess the
		// binding for as long as the window is open.
		n, err := s.countBindingMismatch(ctx, sw, window)
		if err != nil {
			return nil, 0, err
		}
		s.event(sw, corev1.EventTypeWarning, "EnrollmentRejected", "RedeemJoinToken",
			"Refused an enrollment request whose serial number or MAC address does not match the switch")
		if n >= maxBindingMismatches {
			s.reportConflict(ctx, sw, window, conflictBindingMismatch)
		}
		return nil, 0, refuse(http.StatusForbidden, ReasonBindingMismatch, refused)
	}
	if csrErr != nil {
		// The token is not consumed, so the switch can retry with a correct request.
		return nil, 0, refuse(http.StatusBadRequest, ReasonInvalidRequest, "%s", csrErr)
	}

	// Consume the token. The update carries the resourceVersion of the read
	// above, so of two concurrent redemptions exactly one succeeds.
	now := s.now()
	hash := csrHash(der)
	name := csrName(sw.Name, sw.Spec.ProvisioningGeneration, window, hash)
	if err := s.consumeToken(ctx, sw, secret, record, func(r *tokenRecord) {
		r.RedeemedAt, r.CSRHash, r.CSRName = now, hash, name
	}); err != nil {
		return nil, 0, err
	}
	s.updateStatus(ctx, sw.Name, window, func(st *api.SwitchStatus) {
		st.Enrollment.RedeemedAt = &metav1.Time{Time: now}
		st.Enrollment.CertificateSigningRequest = name
	})
	resp, status, err := s.ensureCSR(ctx, sw, name, der)
	if err != nil {
		return nil, 0, err
	}
	enrollmentRequests.Inc()
	if Approval(sw) == api.EnrollmentApprovalManual {
		s.event(sw, corev1.EventTypeNormal, "EnrollmentRequested", "RedeemJoinToken",
			"Join token redeemed; CertificateSigningRequest %s waits for manual approval (spec.enrollment.approval: Manual)", name)
	} else {
		s.event(sw, corev1.EventTypeNormal, "EnrollmentRequested", "RedeemJoinToken", "Join token redeemed; created CertificateSigningRequest %s", name)
	}
	return resp, status, nil
}

// ensureCSR creates the CertificateSigningRequest for a redeemed token, or
// finds the one created by an earlier attempt of the same request.
func (s *Server) ensureCSR(ctx context.Context, sw *api.Switch, name string, der []byte) (*EnrollResponse, int, error) {
	resp := &EnrollResponse{
		CertificateSigningRequestName: name,
		Username:                      api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
		Approval:                      Approval(sw),
	}
	want := newCSR(sw, name, der, *sw.Status.Enrollment.WindowExpiresAt, s.lifetime)
	err := s.csrs.Create(ctx, want.DeepCopy())
	switch {
	case err == nil:
		return resp, http.StatusCreated, nil
	case apierrors.IsAlreadyExists(err):
		existing, err := s.csrs.Get(ctx, name)
		if err != nil {
			return nil, 0, err
		}
		// Labels and annotations are the creator's to choose. Only
		// spec.username, which kube-apiserver sets, and the request itself
		// show that this is the object the server created for this request.
		if !s.createdByUs(existing) || !bytes.Equal(existing.Spec.Request, want.Spec.Request) ||
			existing.Spec.SignerName != want.Spec.SignerName || existing.Annotations[CSRAnnotationSwitch] != sw.Name {
			s.reportConflict(ctx, sw, WindowKey(sw), conflictForeignRequest)
			return nil, 0, refuse(http.StatusConflict, ReasonConflict,
				"CertificateSigningRequest %s exists but is not the request the provisioning server created for switch %q", name, sw.Name)
		}
		return resp, http.StatusOK, nil
	default:
		return nil, 0, fmt.Errorf("creating CertificateSigningRequest for switch %q: %w", sw.Name, err)
	}
}

// createdByUs reports whether the provisioning server created a request.
// Without its own user name it trusts no existing request.
func (s *Server) createdByUs(csr *certificatesv1.CertificateSigningRequest) bool {
	return s.requester != "" && csr.Spec.Username == s.requester
}

// Causes of an EnrollmentConflict.
type conflictCause int

const (
	conflictRedeemedTwice conflictCause = iota
	conflictSupersededToken
	conflictIssueAfterRedemption
	conflictForeignRequest
	conflictBindingMismatch
)

func (c conflictCause) describe() string {
	switch c {
	case conflictSupersededToken:
		return "A join token that a later ZTP response of this provisioning window replaced was presented"
	case conflictIssueAfterRedemption:
		return "The ZTP script was requested again after this provisioning window's join token had been redeemed"
	case conflictBindingMismatch:
		return fmt.Sprintf("The join token of this provisioning window was presented %d times with a serial number or MAC address that does not match the Switch, and is not redeemed any more; check spec.serialNumber and spec.macAddress and open a new window", maxBindingMismatches)
	case conflictForeignRequest:
		return "Someone else created a CertificateSigningRequest under the name of this provisioning window's enrollment request"
	default:
		return "A join token of this provisioning window was presented again after it had been redeemed"
	}
}

// markSupersededPresented records in the token Secret that a superseded
// token was presented, so that the window's current token is not redeemed.
func (s *Server) markSupersededPresented(ctx context.Context, sw *api.Switch, window string) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := s.getTokenSecret(ctx, sw)
		if err != nil {
			return err
		}
		record, err := decodeTokenSecret(secret)
		if err != nil {
			return err
		}
		if record.Window != window || record.redeemed() || !record.SupersededPresentedAt.IsZero() {
			return nil
		}
		record.SupersededPresentedAt = s.now()
		encodeTokenSecret(secret, record)
		return s.secrets.Update(ctx, secret)
	})
	if err != nil {
		return fmt.Errorf("recording a superseded join token of switch %q: %w", sw.Name, err)
	}
	return nil
}

// consumeToken writes the redemption (redeem) into the join token Secret
// read for the request. The write carries the resourceVersion of that read,
// so of two concurrent redemptions exactly one succeeds.
func (s *Server) consumeToken(ctx context.Context, sw *api.Switch, secret *corev1.Secret, record *tokenRecord, redeem func(*tokenRecord)) error {
	window := WindowKey(sw)
	for attempt := 1; ; attempt++ {
		read := *record
		redeem(record)
		encodeTokenSecret(secret, record)
		err := s.secrets.Update(ctx, secret)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("consuming join token of switch %q: %w", sw.Name, err)
		}
		// A presentation with a wrong binding counts in the same Secret
		// (countBindingMismatch). If that is all that changed, this request
		// is still the first correct one and is checked again; anything else
		// means someone else redeemed or reissued the token in between.
		fresh, freshRecord, onlyCounted, err := s.onlyMismatchCounted(ctx, sw, &read)
		if err != nil {
			return err
		}
		if !onlyCounted || attempt >= maxRedeemAttempts {
			s.reportConflict(ctx, sw, window, conflictRedeemedTwice)
			return refuse(http.StatusConflict, ReasonConflict, "the join token of switch %q was redeemed concurrently", sw.Name)
		}
		if freshRecord.BindingMismatches >= maxBindingMismatches {
			s.reportConflict(ctx, sw, window, conflictBindingMismatch)
			return refuse(http.StatusConflict, ReasonConflict,
				"the join token of switch %q was presented with a serial number or MAC address that does not match too often; open a new window", sw.Name)
		}
		secret, record = fresh, freshRecord
	}
}

// maxRedeemAttempts bounds how often a redemption is tried again after its
// write of the token Secret lost only to the binding mismatch counter.
const maxRedeemAttempts = maxBindingMismatches + 1

// onlyMismatchCounted re-reads the join token Secret after a redemption's
// write of it conflicted, and reports whether the record differs from read,
// the record that redemption checked, in nothing but a higher binding
// mismatch count.
func (s *Server) onlyMismatchCounted(ctx context.Context, sw *api.Switch, read *tokenRecord) (*corev1.Secret, *tokenRecord, bool, error) {
	secret, err := s.getTokenSecret(ctx, sw)
	var refusal *Error
	if apierrors.IsNotFound(err) || errors.Is(err, errEarlierSwitchToken) || errors.As(err, &refusal) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	record, err := decodeTokenSecret(secret)
	if err != nil {
		return nil, nil, false, err
	}
	if record.BindingMismatches <= read.BindingMismatches {
		return nil, nil, false, nil
	}
	counted := *record
	counted.BindingMismatches = read.BindingMismatches
	return secret, record, reflect.DeepEqual(&counted, read), nil
}

// countBindingMismatch records in the token Secret that the window's token
// was presented with a binding that does not match, and returns how often
// that happened in the window.
func (s *Server) countBindingMismatch(ctx context.Context, sw *api.Switch, window string) (int, error) {
	n := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := s.getTokenSecret(ctx, sw)
		if err != nil {
			return err
		}
		record, err := decodeTokenSecret(secret)
		if err != nil {
			return err
		}
		if record.Window != window || record.redeemed() {
			n = record.BindingMismatches
			return nil
		}
		record.BindingMismatches++
		n = record.BindingMismatches
		encodeTokenSecret(secret, record)
		return s.secrets.Update(ctx, secret)
	})
	if err != nil {
		return 0, fmt.Errorf("recording a binding mismatch of switch %q: %w", sw.Name, err)
	}
	return n, nil
}

func (s *Server) reportConflict(ctx context.Context, sw *api.Switch, window string, cause conflictCause) {
	enrollmentConflicts.WithLabelValues(sw.Name).Inc()
	s.event(sw, corev1.EventTypeWarning, ReasonConflict, "RedeemJoinToken",
		"%s (provisioning generation %d); either the switch lost its key or ran ZTP twice, or someone else tried to enroll in its place", cause.describe(), sw.Spec.ProvisioningGeneration)
	slog.Warn("enrollment conflict", "switch", sw.Name, "provisioningGeneration", sw.Spec.ProvisioningGeneration, "cause", cause.describe())
	s.updateStatus(ctx, sw.Name, window, func(st *api.SwitchStatus) {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: api.SwitchConditionEnrollmentConflict, Status: metav1.ConditionTrue, Reason: ReasonConflict,
			ObservedGeneration: sw.Generation,
			Message:            cause.describe() + ". Check which device holds the enrolled identity; bump spec.provisioningGeneration to replace it.",
		})
	})
}

// updateStatus patches the Switch status if its window is still the given one.
// Status is informational; the token Secret is authoritative, so a failed
// status write is logged and not returned.
func (s *Server) updateStatus(ctx context.Context, name, window string, mutate func(*api.SwitchStatus)) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		sw := &api.Switch{}
		if err := s.reader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
			return err
		}
		if WindowKey(sw) != window || sw.Status.Enrollment == nil {
			return nil
		}
		original := sw.DeepCopy()
		mutate(&sw.Status)
		return s.status.Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		slog.Error("updating Switch enrollment status", "switch", name, "err", err)
	}
}

func (s *Server) serveCertificate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	csr, err := s.csrs.Get(r.Context(), name)
	if apierrors.IsNotFound(err) || (err == nil && (csr.Labels[CSRLabelEnrollment] != labelTrue || !s.createdByUs(csr))) {
		writeError(w, &Error{Status: http.StatusNotFound, Msg: "no such enrollment request"})
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	resp := CertificateResponse{Status: "Pending"}
	status := http.StatusAccepted
	for _, c := range csr.Status.Conditions {
		switch c.Type {
		case certificatesv1.CertificateDenied:
			resp, status = CertificateResponse{Status: "Denied", Message: c.Message}, http.StatusForbidden
		case certificatesv1.CertificateFailed:
			resp, status = CertificateResponse{Status: "Failed", Message: c.Message}, http.StatusForbidden
		}
	}
	if status == http.StatusAccepted && len(csr.Status.Certificate) > 0 {
		resp, status = CertificateResponse{Status: "Issued", Certificate: string(csr.Status.Certificate)}, http.StatusOK
	}
	writeJSON(w, status, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("writing enrollment response", "err", err)
	}
}

func writeError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		slog.Error("enrollment request failed", "err", err)
		e = &Error{Status: http.StatusInternalServerError, Msg: "internal error"}
	}
	writeJSON(w, e.Status, map[string]string{"error": e.Msg})
}
