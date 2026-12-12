// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

//go:embed templates
var templateFS embed.FS

type SwitchType string

const (
	SwitchTypeLeaf  SwitchType = "leaf"
	SwitchTypeSpine SwitchType = "spine"
)

type Config struct {
	// SearchDomain works like this:
	//
	//   $zone.infra.$environment.ironcore.dev
	//
	// Where zone is the region and availability zone, e.g. wdf-a; and
	// environment is one of dev, staging, canary, or live.
	//
	// Based on the type and ID each device will get a name such as spine-2 or
	// oob-leaf-1 to create FQDNs like this:
	//
	//   spine-2.region-b.infra.staging.ironcore.dev
	//
	// which uniqely identifies each device.
	SearchDomain string `json:"searchDomain"`
	// DHCPServerAddr for the relay to send DHCP packets to.
	//
	// Example:
	//
	//   2001:db8::547
	DHCPServerAddr string                          `json:"dhcpServerAddr"`
	SwitchParams   map[netip.Addr]SwitchParameters `json:"switchParams"`
}

type SwitchParameters struct {
	Type SwitchType `json:"type"`
	ID   int        `json:"id"`
	// Prefix must be a /64 for this sepcific switch.
	//
	// Example:
	//
	//   2001:db8::/64
	Prefix netip.Prefix `json:"prefix"`
	// IP should be the first /128 of the Prefix above.
	//
	// Example:
	//
	//   2001:db8::/128
	IP       netip.Prefix `json:"ip"`
	ASNumber int          `json:"asNumber"`
}

type handler struct {
	t *template.Template
	m map[netip.Addr]SwitchParameters
}

type configMapHandler struct {
	reader client.Reader
}

type generatedHandler struct {
	reader                    client.Reader
	controlKubeconfigFilePath string
	enrollment                *EnrollmentOptions
}

// GeneratedOptions configures declarative, Switch-backed ZTP rendering.
type GeneratedOptions struct {
	// ControlKubeconfigFile is an optional kubeconfig mounted into the operator
	// pod. It is injected only into generated containers that
	// explicitly opt in.
	ControlKubeconfigFile string

	// Enrollment, when set, adds the enrollment bootstrap to the script of
	// every Switch with a positive spec.provisioningGeneration.
	Enrollment *EnrollmentOptions

	// RateLimit, when set, wraps the /ztp handler. With enrollment /ztp
	// issues join tokens to unauthenticated clients and is limited like the
	// enrollment endpoints.
	RateLimit func(http.Handler) http.Handler
}

// TokenIssuer issues a join token for a switch whose provisioning window is open.
type TokenIssuer interface {
	IssueToken(ctx context.Context, sw *networkingv1alpha1.Switch) (string, error)
}

// EnrollmentOptions configures the enrollment bootstrap in generated scripts.
type EnrollmentOptions struct {
	Issuer TokenIssuer
	// APIServer is the kube-apiserver URL switches connect to.
	APIServer string
	// APIServerCABundle is the PEM CA bundle that verifies APIServer.
	APIServerCABundle []byte
	// ServerURL is the provisioning server's base URL as switches reach it.
	// When empty it is derived from the ZTP request.
	ServerURL string
	// Switchlet optionally identifies the switchlet artifact.
	Switchlet *enrollment.SwitchletArtifact
}

func Register(mux *http.ServeMux, c Config) {
	t := template.New("ztp-scripts")
	t = t.Funcs(template.FuncMap{
		"add":             func(a, b int) int { return a + b },
		"dhcpServerAddr":  func() string { return c.DHCPServerAddr },
		"searchDomain":    func() string { return c.SearchDomain },
		"interfacePrefix": interfacePrefix,
	})
	t = template.Must(t.ParseFS(
		templateFS,
		"templates/leaf.sh.gotmpl",
		"templates/spine.sh.gotmpl",
	))

	mux.Handle("GET /ztp", &handler{t: t, m: c.SwitchParams})
}

// RegisterConfigMap serves the script referenced by the Switch whose ZTP
// source address matches the requesting client. It deliberately has no
// template fallback: configmap mode must fail closed.
func RegisterConfigMap(mux *http.ServeMux, reader client.Reader) {
	mux.Handle("GET /ztp", &configMapHandler{reader: reader})
}

// RegisterGenerated renders a complete ZTP script from the matching Switch
// object. Unlike configmap mode, no user-provided ZTP script is read or
// modified.
func RegisterGenerated(mux *http.ServeMux, reader client.Reader, options GeneratedOptions) {
	var h http.Handler = &generatedHandler{
		reader:                    reader,
		controlKubeconfigFilePath: options.ControlKubeconfigFile,
		enrollment:                options.Enrollment,
	}
	if options.RateLimit != nil {
		h = options.RateLimit(h)
	}
	mux.Handle("GET /ztp", h)
}

// interfacePrefix takes the interface ID and the /64 prefix of the switch and
// reserves a unique /112 prefix for each interface based on the interface ID.
func interfacePrefix(prefix netip.Prefix, interfaceID int) (string, error) {
	if prefix.Bits() != 64 {
		return "", fmt.Errorf("unexpected prefix size %d, want 64", prefix.Bits())
	}

	b := prefix.Addr().AsSlice()
	b[13] = byte(interfaceID) + 1

	a, _ := netip.AddrFromSlice(b)

	prefix = netip.PrefixFrom(a, 112)
	return prefix.String(), nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		handleErr(w, err)
		return
	}

	c, ok := h.m[ap.Addr()]
	if !ok {
		handleErr(w, fmt.Errorf("unknown ip '%s'", ap.Addr().String()))
		return
	}

	switch c.Type {
	case SwitchTypeLeaf:
		err = h.t.ExecuteTemplate(w, "leaf.sh.gotmpl", c)
	case SwitchTypeSpine:
		err = h.t.ExecuteTemplate(w, "spine.sh.gotmpl", c)
	default:
		// Never answer 200 with an empty script: the switch would treat ZTP as done.
		err = fmt.Errorf("unsupported switch type %q for %s (supported: %q, %q)", c.Type, ap.Addr(), SwitchTypeLeaf, SwitchTypeSpine)
	}
	if err != nil {
		handleErr(w, err)
		return
	}
}

func (h *configMapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	matched, err := matchingSwitch(r, h.reader)
	if err != nil {
		handleErr(w, err)
		return
	}
	if matched.Spec.ZTP.ScriptRef == nil {
		handleErr(w, fmt.Errorf("switch %q has no ztp.scriptRef for configmap mode", matched.Name))
		return
	}

	ref := matched.Spec.ZTP.ScriptRef
	configMap := &corev1.ConfigMap{}
	if err := h.reader.Get(r.Context(), types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, configMap); err != nil {
		handleErr(w, fmt.Errorf("getting ZTP ConfigMap %s/%s: %w", ref.Namespace, ref.Name, err))
		return
	}
	script, ok := configMap.Data[ref.Key]
	if !ok {
		handleErr(w, fmt.Errorf("ZTP ConfigMap %s/%s has no key %q", ref.Namespace, ref.Name, ref.Key))
		return
	}

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	if _, err := fmt.Fprint(w, script); err != nil {
		slog.Error("failed to write ZTP ConfigMap script", "switch", matched.Name, "err", err)
	}
}

func (h *generatedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	matched, err := matchingSwitch(r, h.reader)
	if err != nil {
		handleErr(w, err)
		return
	}

	data, err := buildGeneratedModeTemplateData(matched, h.controlKubeconfigFilePath)
	if err != nil {
		handleErr(w, fmt.Errorf("rendering generated ZTP for switch %q: %w", matched.Name, err))
		return
	}
	// The token is issued last, once everything else rendered, so that a
	// broken Switch spec does not burn tokens.
	if h.enrollment != nil && matched.Spec.ProvisioningGeneration > 0 {
		data.Enrollment, err = h.enrollmentData(r, matched)
		var refusal *enrollment.Error
		switch {
		case err == nil:
		case errors.As(err, &refusal) && refusal.WindowSpent() && !enrollment.InjectsControlKubeconfig(matched):
			// The window issues no further token until a spec change opens
			// a new one, so the rest of the script is served instead of
			// being withheld. Conflicts (a fetch after redemption) were
			// already reported by the issuer.
			data.EnrollmentSkipped = refusal.Msg
			w.Header().Set(EnrollmentHeader, refusal.Reason)
			slog.Info("serving generated ZTP without enrollment bootstrap", "switch", matched.Name, "reason", refusal.Reason)
		default:
			handleErr(w, fmt.Errorf("enrollment bootstrap for switch %q: %w", matched.Name, err))
			return
		}
	}
	script, err := executeGeneratedScript(data)
	if err != nil {
		handleErr(w, fmt.Errorf("rendering generated ZTP for switch %q: %w", matched.Name, err))
		return
	}

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	if _, err := fmt.Fprint(w, script); err != nil {
		slog.Error("failed to write generated ZTP script", "switch", matched.Name, "err", err)
	}
}

// EnrollmentHeader carries the reason when a generated script that would
// enroll the switch is served without the enrollment bootstrap.
const EnrollmentHeader = "X-Sonic-Enrollment"

func matchingSwitch(r *http.Request, reader client.Reader) (*networkingv1alpha1.Switch, error) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return nil, err
	}

	switches := &networkingv1alpha1.SwitchList{}
	if err := reader.List(r.Context(), switches); err != nil {
		return nil, fmt.Errorf("listing switches for ZTP: %w", err)
	}

	var matched *networkingv1alpha1.Switch
	for i := range switches.Items {
		switchConfig := switches.Items[i].Spec.ZTP
		if switchConfig == nil {
			continue
		}
		configuredAddr, err := netip.ParseAddr(switchConfig.SourceAddress)
		if err != nil {
			// One misconfigured Switch must not block provisioning of all others.
			slog.Warn("ignoring switch with invalid ZTP source address", "switch", switches.Items[i].Name, "sourceAddress", switchConfig.SourceAddress, "err", err)
			continue
		}
		// Compare unmapped so an IPv4-mapped IPv6 peer matches its IPv4 form.
		if configuredAddr.Unmap() != ap.Addr().Unmap() {
			continue
		}
		if matched != nil {
			return nil, fmt.Errorf("multiple switches use ZTP source address %q", ap.Addr())
		}
		matched = &switches.Items[i]
	}
	if matched == nil {
		return nil, fmt.Errorf("no switch configured for ZTP source address %q", ap.Addr())
	}
	return matched, nil
}

func (h *generatedHandler) enrollmentData(r *http.Request, sw *networkingv1alpha1.Switch) (*generatedModeEnrollmentData, error) {
	base := strings.TrimSuffix(h.enrollment.ServerURL, "/")
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	token, err := h.enrollment.Issuer.IssueToken(r.Context(), sw)
	if err != nil {
		return nil, err
	}
	bootstrap := enrollment.Bootstrap{
		Switch:                           sw.Name,
		ProvisioningGeneration:           sw.Spec.ProvisioningGeneration,
		Username:                         networkingv1alpha1.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
		Group:                            networkingv1alpha1.SwitchIdentityGroup,
		JoinToken:                        token,
		EnrollURL:                        base + enrollment.EnrollPath,
		CertificateURL:                   base + enrollment.CertificatePath,
		RenewalCertificateSigningRequest: enrollment.RenewalCSRName(sw.Name),
		APIServer:                        h.enrollment.APIServer,
		APIServerCABundle:                string(h.enrollment.APIServerCABundle),
		Switchlet:                        h.enrollment.Switchlet,
	}
	encoded, err := json.Marshal(bootstrap)
	if err != nil {
		return nil, err
	}
	return &generatedModeEnrollmentData{
		Path:             enrollment.BootstrapPath,
		Dir:              path.Dir(enrollment.BootstrapPath),
		EncodedBootstrap: base64.StdEncoding.EncodeToString(encoded),
	}, nil
}

func handleErr(w http.ResponseWriter, e error) {
	var withStatus interface{ HTTPStatus() int }
	if errors.As(e, &withStatus) {
		w.WriteHeader(withStatus.HTTPStatus())
		if _, err := fmt.Fprint(w, e.Error()); err != nil {
			slog.Error("failed to write back previous error", "e", e, "err", err)
		}
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	_, err := fmt.Fprint(w, e.Error())
	if err != nil {
		slog.Error("failed to write back previous error", "e", e, "err", err)
	}
}
