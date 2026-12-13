// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"google.golang.org/grpc"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

var (
	switchletMode           = flag.Bool("switchlet", false, "Run as switchlet: watch this switch's SwitchConfig in kube-apiserver with the client certificate from enrollment, apply each generation through the transaction engine and confirm it by writing status over a new connection. Every state-changing gRPC RPC (writes, recovery, ApplySwitchConfig, host and artifact writes) is then refused with FailedPrecondition; read RPCs stay served. Requires --switchconfig-transactions. Without --tls-cert-file no gRPC server is started")
	switchletBootstrapFile  = flag.String("switchlet-bootstrap-file", enrollment.BootstrapPath, "Bootstrap written by the generated ZTP script: switch name, identity, join token, kube-apiserver URL and CA")
	switchletCredentialsDir = flag.String("switchlet-credentials-dir", "/var/lib/sonic-operator/switchlet", "Private (0700) directory of the switch's private key and client certificate; the key is generated here and never leaves the switch")
	switchletSerialNumber   = flag.String("switchlet-serial-number", "", "Serial number the join token is bound to (Switch spec.serialNumber)")
	switchletMACAddress     = flag.String("switchlet-mac-address", "", "MAC address the join token is bound to (Switch spec.macAddress); read from --switchlet-mac-address-file when empty")
	switchletMACAddressFile = flag.String("switchlet-mac-address-file", "/sys/class/net/eth0/address", "File holding the MAC address the join token is bound to")
	switchletRenewal        = flag.Bool("switchlet-renew-certificate", true, "Renew the client certificate through the CSR API at two thirds of its lifetime, and re-enroll through a new provisioning window once it expired")
)

// localApply marks a request that the switchlet hands to ApplySwitchConfig
// in-process.
type localApply struct{}

func isLocalApply(ctx context.Context) bool { v, _ := ctx.Value(localApply{}).(bool); return v }

// errSwitchletDelivery refuses a gRPC delivery while the agent runs as
// switchlet: the generation comes from kube-apiserver only.
var errSwitchletDelivery = errors.New("the agent runs as switchlet and receives SwitchConfig generations from kube-apiserver; deliver this switch by push only with --switchlet off")

// switchletApplier hands generations from the switchlet to the same
// handler, write gates and transaction engine as the gRPC ApplySwitchConfig.
type switchletApplier struct {
	server *proxyServer
	gate   grpc.UnaryServerInterceptor
}

func newSwitchletApplier(server *proxyServer, c ceiling.Ceiling) *switchletApplier {
	interceptors := []grpc.UnaryServerInterceptor{ceilingWriteGate(c), baseWriteGate(c)}
	if c.ObserveOnly() {
		interceptors = append(interceptors, readOnlyInterceptor)
	}
	return &switchletApplier{server: server, gate: chainUnary(interceptors...)}
}

// chainUnary chains interceptors the way grpc.ChainUnaryInterceptor does.
func chainUnary(interceptors ...grpc.UnaryServerInterceptor) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		next := handler
		for i := len(interceptors) - 1; i >= 0; i-- {
			ic, h := interceptors[i], next
			next = func(ctx context.Context, req any) (any, error) { return ic(ctx, req, info, h) }
		}
		return next(ctx, req)
	}
}

func (a *switchletApplier) ApplySwitchConfig(ctx context.Context, d *agent.SwitchConfigDelivery) (switchlet.ApplyResult, error) {
	if err := agent.ValidateSwitchConfigDelivery(d); err != nil {
		return switchlet.ApplyResult{}, err
	}
	req := &pb.ApplySwitchConfigRequest{SwitchConfigUid: d.SwitchConfigUID, Generation: d.Generation, Ownership: client.SwitchConfigOwnershipToProto(d.Ownership), RequireTransaction: d.RequireTransaction}
	for _, e := range d.Entries {
		req.Entries = append(req.Entries, &pb.SwitchConfigEntry{Source: e.Source, Network: &pb.NetworkRequest{Kind: e.Network.Kind, OwnerId: e.Network.OwnerID, SpecJson: e.Network.Spec}})
	}
	ctx = context.WithValue(ctx, localApply{}, true)
	out, err := a.gate(ctx, req, &grpc.UnaryServerInfo{Server: a.server, FullMethod: pb.SwitchAgentService_ApplySwitchConfig_FullMethodName}, func(ctx context.Context, req any) (any, error) {
		return a.server.ApplySwitchConfig(ctx, req.(*pb.ApplySwitchConfigRequest))
	})
	if err != nil {
		return switchlet.ApplyResult{}, err
	}
	resp := out.(*pb.ApplySwitchConfigResponse)
	res := switchlet.ApplyResult{Code: resp.GetStatus().GetCode(), Message: resp.GetStatus().GetMessage(), Ownership: resp.GetOwnership(), Deleted: resp.GetDeleted(), DeleteBlocked: resp.GetDeleteBlocked()}
	if res.Code == 0 && !resp.GetTransactional() {
		return res, errors.New("the generation was not applied through the transaction engine")
	}
	for _, r := range resp.GetResults() {
		er := agent.SwitchConfigEntryResult{Source: r.GetSource(), Attempted: r.GetAttempted(), Reason: r.GetReason()}
		if st := r.GetStatus(); st != nil {
			er.Status = &agent.Status{Code: st.GetCode(), Message: st.GetMessage()}
		}
		res.Results = append(res.Results, er)
	}
	return res, nil
}

func (a *switchletApplier) EngineStatus(ctx context.Context) (txn.Status, error) {
	if a.server.transactions == nil {
		return txn.Status{}, errors.New("the transaction engine is not configured")
	}
	return a.server.transactions.Status(ctx)
}

func (a *switchletApplier) Claims(ctx context.Context) ([]string, error) {
	claims := map[string]bool{}
	if b, ok := a.server.SwitchAgent.(networkOwnershipBackend); ok {
		journal, err := b.NetworkClaims(ctx)
		if err != nil {
			return nil, err
		}
		maps.Copy(claims, journal)
	}
	if a.server.ownership != nil {
		record, err := a.server.ownership.load()
		if err != nil {
			return nil, err
		}
		if record != nil {
			for _, c := range record.Claims {
				claims[c] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(claims)), nil
}

func (a *switchletApplier) OwnershipUnknown(context.Context) (bool, error) {
	if a.server.ownership == nil {
		return false, nil
	}
	record, err := a.server.ownership.load()
	if err != nil {
		// An unusable record is not trusted: ownership is unknown, as in
		// prepareOwnership.
		return true, nil
	}
	return record == nil, nil
}

// switchletOptions are the switchlet's command line settings.
type switchletOptions struct {
	BootstrapFile  string
	CredentialsDir string
	Device         func() (switchlet.Device, error)
	Renewal        bool
	// Commands serves SwitchCommand (--switchlet-commands).
	Commands      bool
	CommandOutput int
	// CommandRecordDir is switchlet.Config.CommandRecordDir.
	CommandRecordDir string
	// EnrollPoll is the interval between enrollment certificate polls.
	// Default switchlet.DefaultEnrollPoll.
	EnrollPoll time.Duration
	Logf       func(string, ...any)
	// Now is the switch's clock. Default time.Now.
	Now func() time.Time
}

func (o switchletOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func switchletOptionsFromFlags() switchletOptions {
	return switchletOptions{
		BootstrapFile:  *switchletBootstrapFile,
		CredentialsDir: *switchletCredentialsDir,
		Device: func() (switchlet.Device, error) {
			return switchlet.ReadDevice(*switchletSerialNumber, *switchletMACAddress, *switchletMACAddressFile)
		},
		Renewal:          *switchletRenewal,
		Commands:         *switchletCommands,
		CommandOutput:    *switchletCommandOutput,
		CommandRecordDir: *switchletCommandRecord,
		Logf:             log.Printf,
	}
}

// switchletConfirmer is the engine's confirmation in switchlet mode. It is
// set before the engine opens and bound to the switchlet once that runs.
type switchletConfirmer struct {
	bound chan *switchlet.Switchlet
}

func newSwitchletConfirmer() *switchletConfirmer {
	return &switchletConfirmer{bound: make(chan *switchlet.Switchlet, 1)}
}

func (c *switchletConfirmer) bind(s *switchlet.Switchlet) { c.bound <- s }

func (c *switchletConfirmer) confirm(ctx context.Context, g txn.Generation) error {
	select {
	case s := <-c.bound:
		c.bound <- s
		return s.Confirm(ctx, g)
	default:
		return errors.New("the switchlet is not connected to kube-apiserver yet")
	}
}

// newSwitchletConfirmerFor returns the engine's confirmation in switchlet
// mode: the switchlet's status write over a new connection, not a repeated
// delivery. Outside switchlet mode both are nil.
func newSwitchletConfirmerFor(enabled bool) (*switchletConfirmer, func(context.Context, txn.Generation) error) {
	if !enabled {
		return nil, nil
	}
	c := newSwitchletConfirmer()
	return c, c.confirm
}

// runSwitchlet starts the switchlet. Without a gRPC server it runs in the
// foreground; the agent exits when it stops.
func runSwitchlet(server *proxyServer, writes ceiling.Ceiling, confirmer *switchletConfirmer, serveGRPC bool) {
	done := make(chan error, 1)
	go func() {
		done <- startSwitchlet(context.Background(), server, writes, confirmer, switchletOptionsFromFlags())
	}()
	if !serveGRPC {
		log.Fatalf("switchlet stopped: %v", <-done)
	}
	go func() { log.Fatalf("switchlet stopped: %v", <-done) }()
}

// startSwitchlet enrolls if needed and runs the switchlet until ctx ends.
func startSwitchlet(ctx context.Context, server *proxyServer, writes ceiling.Ceiling, confirmer *switchletConfirmer, o switchletOptions) error {
	creds, err := switchlet.OpenCredentials(o.CredentialsDir)
	if err != nil {
		return err
	}
	b, err := waitForBootstrap(ctx, o)
	if err != nil {
		return err
	}
	enroll := func(ctx context.Context) error { return enrollSwitch(ctx, creds, o) }
	if _, leaf := creds.Current(); switchlet.Expired(leaf, o.now()) || enrollAtStart(leaf.Subject.CommonName, b, o) {
		attempt := enroll
		if !switchlet.Expired(leaf, o.now()) {
			// A valid certificate is not used: the bootstrap's identity
			// replaces it. Say why the switchlet does not start.
			attempt = explainHeldStart(enroll, leaf.Subject.CommonName, leaf.NotAfter, b, o, heldStartLogInterval)
		}
		if err := retryUntil(ctx, attempt, o.Logf); err != nil {
			return err
		}
	}
	var renewal *switchlet.RenewalConfig
	if o.Renewal {
		renewal = &switchlet.RenewalConfig{
			Reenroll: func(ctx context.Context) error { return retryUntil(ctx, enroll, o.Logf) },
			// The bootstrap is read with the same 0600 checks as at start.
			Identity: func() (string, string, error) {
				b, err := switchlet.LoadBootstrap(o.BootstrapFile)
				if err != nil {
					return "", "", err
				}
				return b.Switch, b.Username, nil
			},
		}
	}
	var commander switchlet.Commander
	if o.Commands {
		if o.CommandOutput <= 0 || o.CommandOutput > switchlet.MaxCommandOutput {
			return fmt.Errorf("--switchlet-command-output-bytes must be between 1 and %d", switchlet.MaxCommandOutput)
		}
		commander = newSwitchletCommander(server, writes)
	}
	s, err := switchlet.New(switchlet.Config{
		Endpoint: switchlet.EndpointOf(b), Credentials: creds, Name: b.Switch, Username: b.Username,
		Applier: newSwitchletApplier(server, writes), DriverVersion: releaseinfo.Current().SourceCommit, Renewal: renewal,
		Commander: commander, MaxCommandOutput: o.CommandOutput, CommandRecordDir: o.CommandRecordDir, Logf: o.Logf,
	})
	if err != nil {
		return err
	}
	confirmer.bind(s)
	o.Logf("switchlet: watching SwitchConfig %s as %s at %s", b.Switch, b.Username, b.APIServer)
	s.Run(ctx)
	return ctx.Err()
}

// enrollAtStart reports whether the switchlet enrolls as the bootstrap's
// identity before it starts although it holds a valid certificate for
// current. It does for a newer provisioning generation of the same Switch
// object. A bootstrap that is not newer is stale and must not replace a
// newer identity. One of another Switch object of the same name cannot be
// ordered against current: with rotation, the switchlet starts with current
// and re-enrolls once kube-apiserver refuses it; without rotation nothing
// would, so it enrolls now, as before.
func enrollAtStart(current string, b *enrollment.Bootstrap, o switchletOptions) bool {
	if current == b.Username {
		return false
	}
	switch switchlet.CompareIdentity(b.Username, current, b.Switch) {
	case switchlet.IdentityNewer:
		return true
	case switchlet.IdentityOtherObject:
		if o.Renewal {
			o.Logf("switchlet: the bootstrap names %s of another Switch object than the client certificate's %s; starting with the certificate, re-enrolling once kube-apiserver refuses it", b.Username, current)
			return false
		}
		return true
	default:
		o.Logf("switchlet: the bootstrap names %s, which is not newer than the client certificate's %s; starting with the certificate. Run ZTP again to write the current bootstrap", b.Username, current)
		return false
	}
}

// heldStartLogInterval bounds how often explainHeldStart explains why the
// switchlet does not start.
const heldStartLogInterval = 5 * time.Minute

// explainHeldStart wraps the enrollment at start of a switchlet that holds a
// still valid certificate for current but must enroll as the bootstrap's
// identity first (enrollAtStart). A newer provisioning generation revokes
// current, so the switchlet does not start with it; it starts once it
// enrolled. While enrollment fails, the returned function logs why the
// switchlet is not starting and what the operator can do: at the first
// failure and then at most once per interval (retryUntil logs every
// attempt's error).
//
// Every enrollment attempt (enrollSwitch) reads the bootstrap file again, so
// the explanation does too: after ZTP rewrote the bootstrap for a newer
// generation, it names the identity the switchlet now enrolls as. b is used
// only while the file cannot be read. The advice depends on why enrollment
// failed: only a refused join token needs a new provisioning window.
func explainHeldStart(enroll func(context.Context) error, current string, notAfter time.Time, b *enrollment.Bootstrap, o switchletOptions, interval time.Duration) func(context.Context) error {
	var logged time.Time
	return func(ctx context.Context) error {
		err := enroll(ctx)
		if err == nil || ctx.Err() != nil {
			return err
		}
		now := o.now()
		if !logged.IsZero() && now.Sub(logged) < interval {
			return err
		}
		logged = now
		cur := b
		if fresh, readErr := switchlet.LoadBootstrap(o.BootstrapFile); readErr == nil {
			cur = fresh
		}
		why := fmt.Sprintf("the enrollment bootstrap %s names %s, a newer provisioning generation than the client certificate's %s (valid until %s): bumping spec.provisioningGeneration revoked %s, so the switchlet does not start with it",
			o.BootstrapFile, cur.Username, current, notAfter.UTC().Format(time.RFC3339), current)
		if switchlet.CompareIdentity(cur.Username, current, cur.Switch) == switchlet.IdentityOtherObject {
			why = fmt.Sprintf("the enrollment bootstrap %s names %s of another Switch object than the client certificate's %s (valid until %s), and certificate rotation is off (--switchlet-renew-certificate=false), so the switchlet does not start with the certificate",
				o.BootstrapFile, cur.Username, current, notAfter.UTC().Format(time.RFC3339))
		}
		o.Logf("switchlet: not starting: %s. It starts once it enrolled as %s; until then it does not apply configuration or renew its Lease, and the switch keeps its last applied configuration. Enrollment fails: %v. %s",
			why, cur.Username, err, heldStartAdvice(err, cur, o))
		return err
	}
}

// heldStartAdvice tells the operator what lets a held switchlet start, by
// why its enrollment failed.
func heldStartAdvice(err error, b *enrollment.Bootstrap, o switchletOptions) string {
	var limited *switchlet.RateLimitedError
	switch {
	case errors.Is(err, switchlet.ErrEnrollmentRefused):
		return fmt.Sprintf("To let it start, make the join token in the bootstrap redeemable: open a provisioning window for %s (spec.enrollment.reopenWindow, or spec.provisioningGeneration) and run ZTP on the switch again, which rewrites the bootstrap; the switchlet picks it up on its next attempt", b.Username)
	case errors.As(err, &limited):
		return "The provisioning server rate-limits enrollment requests from this switch's source address; the switchlet waits as asked and retries, nothing has to be done. If many switches share one source NAT, raise the provisioning server's --enrollment-rate-per-source"
	default:
		return fmt.Sprintf("The join token was not refused, so no new provisioning window is needed: the provisioning server at %s could not be reached or failed, or the switch could not prepare the request (see the error). Check that the server runs and that the switch reaches it; the switchlet retries", b.EnrollURL)
	}
}

// waitForBootstrap waits until the bootstrap of the ZTP script is readable.
func waitForBootstrap(ctx context.Context, o switchletOptions) (*enrollment.Bootstrap, error) {
	for {
		b, err := switchlet.LoadBootstrap(o.BootstrapFile)
		if err == nil {
			return b, nil
		}
		o.Logf("switchlet: waiting for the enrollment bootstrap: %v", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}
}

// enrollSwitch redeems the join token of the current bootstrap for a client
// certificate of the switch's key. A refused or already spent token needs an
// operator: a new provisioning window and a new ZTP run.
func enrollSwitch(ctx context.Context, creds *switchlet.Credentials, o switchletOptions) error {
	b, err := switchlet.LoadBootstrap(o.BootstrapFile)
	if err != nil {
		return err
	}
	if _, leaf := creds.Current(); !switchlet.Expired(leaf, o.now()) && leaf.Subject.CommonName == b.Username {
		if now := o.now(); switchlet.NotYetValid(leaf, now) {
			o.Logf("switchlet: %v", switchlet.ClockBehind(leaf, now))
		}
		return nil
	}
	dev, err := o.Device()
	if err != nil {
		return err
	}
	// The same request on every attempt: a redeemed token is accepted
	// again only with the identical request.
	csr, err := creds.EnrollmentRequest(b.Username)
	if err != nil {
		return err
	}
	certPEM, err := (&switchlet.Enroller{Poll: o.EnrollPoll, Logf: o.Logf}).Enroll(ctx, b, dev, csr)
	if errors.Is(err, switchlet.ErrEnrollmentRefused) {
		return fmt.Errorf("%w; the join token in %s is spent or belongs to an earlier provisioning window: open a new window (spec.provisioningGeneration or spec.enrollment.reopenWindow) and run ZTP on the switch again, which writes a new token; the switchlet picks it up on its next attempt", err, o.BootstrapFile)
	}
	if err != nil {
		return err
	}
	// A certificate that is not valid yet by the switch's clock is kept:
	// the clock is behind the signer's, and enrolling again would fetch the
	// same certificate. Only an expired one means the token was spent on an
	// earlier certificate. It is checked before anything is installed, so
	// that an expired certificate never replaces a valid one in client.pem.
	leaf, err := creds.Check(certPEM, b.Username)
	if err != nil {
		return fmt.Errorf("install the enrolled certificate: %w", err)
	}
	now := o.now()
	if switchlet.Expired(leaf, now) {
		return fmt.Errorf("%w: the join token of this bootstrap was already redeemed for a certificate that has expired; set spec.enrollment.reopenWindow on the Switch and run ZTP again", switchlet.ErrEnrollmentRefused)
	}
	if err := creds.Install(certPEM, b.Username); err != nil {
		return fmt.Errorf("install the enrolled certificate: %w", err)
	}
	o.Logf("switchlet: enrolled as %s", b.Username)
	if switchlet.NotYetValid(leaf, now) {
		o.Logf("switchlet: %v", switchlet.ClockBehind(leaf, now))
	}
	return nil
}

// enrollmentRetryWait is how long retryUntil waits after err: 10 seconds,
// a minute once the provisioning server refused the token, and never less
// than the Retry-After of a rate-limited answer.
func enrollmentRetryWait(err error) time.Duration {
	wait := 10 * time.Second
	if errors.Is(err, switchlet.ErrEnrollmentRefused) {
		wait = time.Minute
	}
	return max(wait, switchlet.RetryAfter(err))
}

// retryUntil retries f until it succeeds or ctx ends: every 10 seconds,
// every minute once the provisioning server refused the token, and never
// sooner than a rate-limited answer's Retry-After.
func retryUntil(ctx context.Context, f func(context.Context) error, logf func(string, ...any)) error {
	for {
		err := f(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wait := enrollmentRetryWait(err)
		logf("switchlet: enrollment: %v; retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}
