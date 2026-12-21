// SPDX-License-Identifier: Apache-2.0
// Package artifact implements the bounded site artifact lifecycle shared by the
// controller, mTLS agent facade and independent recovery supervisor.
package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/netip"
	"regexp"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

const MaxBundleBytes = 128 << 20

var shaPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type AgentOptions struct {
	HostConfig    bool   `json:"hostConfig,omitempty"`
	HostGuard     bool   `json:"hostGuard,omitempty"`
	BindAddress   string `json:"bindAddress"`
	Port          int    `json:"port"`
	ReadOnly      bool   `json:"readOnly,omitempty"`
	VLANAuthority bool   `json:"vlanAuthority,omitempty"`
	Breakout      bool   `json:"breakout,omitempty"`
	Network       bool   `json:"network,omitempty"`
	FRRMigration  bool   `json:"frrMigration,omitempty"`
	TrafficPolicy bool   `json:"trafficPolicy,omitempty"`
	Redundancy    bool   `json:"redundancy,omitempty"`
	Artifacts     bool   `json:"artifacts,omitempty"`
	// Transactions runs SwitchConfig generations through the transaction
	// engine (--switchconfig-transactions) with the fixed journal
	// host.FleetTransactionJournalDir of the FleetHostV2 layout.
	Transactions bool `json:"switchConfigTransactions,omitempty"`
	// Ownership keeps the local ownership record at the fixed
	// OwnershipFile (--switchconfig-ownership-file).
	Ownership bool `json:"switchConfigOwnership,omitempty"`
	// ContainerAccess gives the agent the switch's Docker Engine API socket
	// ContainerSocket (--sonic-container-socket).
	ContainerAccess bool `json:"sonicContainerAccess,omitempty"`
	// WriteCeiling is rendered as --write-ceiling next to the deprecated
	// flags above. The agent then permits only the groups both allow, so it
	// can narrow, never widen; a group the flags above do not permit is
	// rejected instead of being silently dropped.
	WriteCeiling []string `json:"writeCeiling,omitempty"`
}

// Fixed switch paths of the typed agent options. The ownership record lives on
// /host, which survives a SONiC image change; /var/lib is in the overlay of the
// running image. The transaction journal is host.FleetTransactionJournalDir,
// the journal the FleetHostV2 watchdog watches. None is configurable, like the
// other journals of the generated unit, so that every switch of the fleet and
// its rollback watchdog agree on them.
const (
	OwnershipDir    = "/host/sonic-operator-switchconfig-ownership"
	OwnershipFile   = OwnershipDir + "/ownership.json"
	ContainerSocket = "/var/run/docker.sock"
)

type File struct {
	Slot   string `json:"slot"`
	SHA256 string `json:"sha256"`
	// Data is transport-only. Never serialize a Bundle into an ownership journal.
	Data []byte `json:"data,omitempty"`
}
type Bundle struct {
	Bootstrap        *Bootstrap    `json:"bootstrap,omitempty"`
	RetireLegacyHook bool          `json:"retireLegacyHook,omitempty"`
	Activation       string        `json:"activation,omitempty"`
	Owner            string        `json:"owner"`
	Target           string        `json:"target"`
	Generation       int64         `json:"generation"`
	Baseline         string        `json:"baseline"`
	Files            []File        `json:"files"`
	Agent            *AgentOptions `json:"agent,omitempty"`
}
type Request struct {
	ContentSession string `json:"contentSession,omitempty"`
	Operation      string `json:"operation"`
	Bundle         Bundle `json:"bundle"`
	Token          string `json:"token,omitempty"`
}
type Result struct {
	Reason        string `json:"reason,omitempty"`
	Configuration bool   `json:"configuration"`
	Runtime       bool   `json:"runtime"`
	Persistence   bool   `json:"persistence"`
	Phase         string `json:"phase"`
	Token         string `json:"token,omitempty"`
	Identity      string `json:"identity,omitempty"`
}

func Digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func (b Bundle) Identity() string {
	b = b.WithoutContent()
	if b.Bootstrap != nil {
		// WithoutContent already copied Bootstrap.
		b.Bootstrap.MigrationFrom = ""
	}
	data, _ := json.Marshal(b)
	return Digest(data)
}

// Empty paths denote platform slots requiring a locally approved baseline map.
// The RPC cannot supply filesystem paths or invent new platform module names.
func Destination(slot string) (string, fs.FileMode, error) {
	switch slot {
	case "AgentBinary":
		return "/usr/local/sbin/sonic-operator-agent", 0755, nil
	case "AgentCertificate":
		return "/etc/sonic-operator-agent/tls.crt", 0600, nil
	case "AgentKey":
		return "/etc/sonic-operator-agent/tls.key", 0600, nil
	case "AgentCA":
		return "/etc/sonic-operator-agent/ca.crt", 0600, nil
	case "PlatformJSON", "HWSKUJSON", "PortConfig", "SAIProfile", "BroadcomConfig", "PlatformWheel", "PlatformInit", "PlatformChassis", "PlatformSFP", "PlatformEEPROM", "PlatformPSU", "PlatformFan", "PlatformThermal", "PlatformAPI", "PlatformComponent", "PlatformFanDrawer":
		return "", 0644, nil
	default:
		return "", 0, fmt.Errorf("unsupported artifact slot")
	}
}
func SecretSlot(slot string) bool {
	return slot == "AgentKey" || slot == "AgentCertificate" || slot == "AgentCA"
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (b Bundle) Validate(content bool) error {
	if b.Agent != nil && b.Agent.HostConfig && (b.Bootstrap == nil || b.Bootstrap.HostRecovery == nil || !b.Agent.HostGuard) {
		return fmt.Errorf("HostConfig requires immutable host recovery and HostGuard")
	}
	if b.Bootstrap != nil && b.Bootstrap.HostRecovery != nil && (b.Agent == nil || !b.Agent.HostGuard) {
		return fmt.Errorf("host baseline requires retained HostGuard")
	}
	if b.Agent != nil && b.Agent.Transactions && (b.Bootstrap == nil || b.Bootstrap.HostRecovery == nil || b.Bootstrap.HostRecovery.JournalLayout != host.FleetLayoutV2) {
		return errTransactionsNeedFleetHostV2
	}
	if b.Bootstrap != nil {
		if err := b.Bootstrap.Validate(content && (len(b.Bootstrap.Supervisor) > 0 || len(b.Bootstrap.Policy) > 0)); err != nil {
			return err
		}
	}
	if b.Activation != "" && b.Activation != "AgentRestart" && b.Activation != "PlatformNextBoot" {
		return fmt.Errorf("unsupported artifact activation")
	}
	if b.Owner == "" || len(b.Owner) > 256 || b.Target == "" || len(b.Target) > 1024 || b.Generation < 1 || b.Baseline == "" || len(b.Baseline) > 256 {
		return fmt.Errorf("artifact ownership and baseline required")
	}
	if len(b.Files) == 0 || len(b.Files) > 64 {
		return fmt.Errorf("artifact file count out of bounds")
	}
	seen := map[string]bool{}
	size := 0
	if b.Bootstrap != nil {
		size = len(b.Bootstrap.Supervisor) + len(b.Bootstrap.Policy)
		_ = b.Bootstrap.HostRecovery.payloads(func(_ string, p *[]byte, _ uint64) error { size += len(*p); return nil })
	}
	for _, f := range b.Files {
		if _, _, err := Destination(f.Slot); err != nil {
			return err
		}
		if seen[f.Slot] || !shaPattern.MatchString(f.SHA256) {
			return fmt.Errorf("invalid or duplicate artifact identity")
		}
		seen[f.Slot] = true
		size += len(f.Data)
		if content && (len(f.Data) == 0 || Digest(f.Data) != f.SHA256) {
			return fmt.Errorf("artifact content verification failed")
		}
	}
	if size > MaxBundleBytes {
		return fmt.Errorf("artifact bundle too large")
	}
	if b.Agent != nil {
		if _, err := AgentUnit(*b.Agent); err != nil {
			return err
		}
	}
	return nil
}

// errTransactionsNeedFleetHostV2 refuses switchConfigTransactions without the
// FleetHostV2 watchdog, the only fleet layout that watches the journal.
var errTransactionsNeedFleetHostV2 = fmt.Errorf("switchConfigTransactions requires bootstrap.hostRecovery with journalLayout %s: only its rollback watchdog watches the transaction journal %s. A switch bootstrapped with %s keeps that layout and cannot enable transactions in place; see \"Switches bootstrapped with FleetHostV1\" in docs/usage/agent.md", host.FleetLayoutV2, host.FleetTransactionJournalDir, host.FleetLayoutV1)

// legacyCeiling is the ceiling the deprecated flags of the generated unit
// permit; the agent intersects --write-ceiling with it.
func (o AgentOptions) legacyCeiling() ceiling.Ceiling {
	return ceiling.FromLegacy(ceiling.Legacy{ReadOnly: o.ReadOnly, AuthoritativeVLANs: o.VLANAuthority, Breakout: o.Breakout, Network: o.Network, FRRMigration: o.FRRMigration, TrafficPolicy: o.TrafficPolicy, Redundancy: o.Redundancy, Host: o.HostConfig, Artifacts: o.Artifacts})
}

// EffectiveCeiling is the write ceiling the agent of the generated unit
// runs with.
func (o AgentOptions) EffectiveCeiling() (ceiling.Ceiling, error) {
	legacy := o.legacyCeiling()
	if o.WriteCeiling == nil {
		return legacy, nil
	}
	if len(o.WriteCeiling) == 0 {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling is empty; omit it or list the permitted groups")
	}
	for _, g := range o.WriteCeiling {
		// Parse would accept "observe-only" alone and trims spaces: only bare
		// group names are rendered into the unit.
		if g == ceiling.ObserveOnly || strings.TrimSpace(g) != g || strings.Contains(g, ",") {
			return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling group %q is not a table group", g)
		}
	}
	c, err := ceiling.Parse(strings.Join(o.WriteCeiling, ","))
	if err != nil {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling: %w", err)
	}
	if !c.Intersect(legacy).Equal(c) {
		return ceiling.Ceiling{}, fmt.Errorf("invalid typed agent options: writeCeiling %s permits groups the unit's other options do not (%s); the agent would drop them. Enable the matching option or remove the group (reboot cannot be permitted through a SwitchArtifact)", c, legacy)
	}
	return c, nil
}

//nolint:gocyclo // One check per typed option; each names its fix.
func AgentUnit(o AgentOptions) ([]byte, error) {
	ip, err := netip.ParseAddr(o.BindAddress)
	if err != nil || ip.Zone() != "" || o.Port < 1 || o.Port > 65535 || (!o.Network && (o.FRRMigration || o.TrafficPolicy || o.Redundancy)) {
		return nil, fmt.Errorf("invalid typed agent options")
	}
	effective, err := o.EffectiveCeiling()
	if err != nil {
		return nil, err
	}
	if o.Transactions && (!effective.Allows(ceiling.Base) || !effective.Allows(ceiling.Network)) {
		return nil, fmt.Errorf("invalid typed agent options: switchConfigTransactions requires network writes (network, not readOnly, and base and network in writeCeiling when it is set)")
	}
	if o.Transactions && !o.HostGuard {
		return nil, fmt.Errorf("invalid typed agent options: switchConfigTransactions requires hostGuard: the rollback watchdog of the %s host recovery baseline watches the transaction journal", host.FleetLayoutV2)
	}
	if o.Ownership && !o.Transactions {
		return nil, fmt.Errorf("invalid typed agent options: switchConfigOwnership requires switchConfigTransactions")
	}
	hostFlags := ""
	if o.HostConfig || o.HostGuard {
		hostFlags = fmt.Sprintf(" --allow-host-config=%t --host-journal-dir=/host/sonic-operator-host-journal", o.HostConfig)
	}
	// Everything below is appended only when its option is set, so that a
	// unit without them stays byte for byte what earlier releases generated.
	pre := ""
	extra := ""
	if o.Transactions {
		// The FleetHostV2 bootstrap creates the journal directory, private,
		// under its install fence, and refuses one that is not private. The
		// unit does not create or chmod it: a missing or non-private
		// directory makes the agent refuse to start, and the update rolls back.
		extra += " --switchconfig-transactions=true --transaction-journal-dir=" + host.FleetTransactionJournalDir
	}
	if o.Ownership {
		// mkdir -p never changes an existing directory: the agent refuses one
		// that is writable by group or others.
		pre += "ExecStartPre=/bin/mkdir -p -m 0700 " + OwnershipDir + "\n"
		extra += " --switchconfig-ownership-file=" + OwnershipFile
	}
	if o.ContainerAccess {
		extra += " --sonic-container-socket=" + ContainerSocket
	}
	if o.WriteCeiling != nil {
		extra += " --write-ceiling=" + effective.String()
	}
	mounts := ""
	if o.Transactions || o.Ownership {
		mounts = "RequiresMountsFor=/host\n"
	}
	return []byte(fmt.Sprintf(`[Unit]
Description=SONiC operator agent
After=network.target sonic-operator-artifact-supervisor.service
%s[Service]
Type=simple
User=root
Group=root
UMask=0077
RuntimeDirectory=sonic-operator-agent
RuntimeDirectoryMode=0700
Environment=GOMEMLIMIT=384MiB
MemoryHigh=512M
MemoryMax=768M
%sExecStart=/usr/local/sbin/sonic-operator-agent --bind-address=%s --port=%d --read-only=%t --tls-cert-file=/etc/sonic-operator-agent/tls.crt --tls-key-file=/etc/sonic-operator-agent/tls.key --tls-client-ca-file=/etc/sonic-operator-agent/ca.crt --allow-authoritative-vlans=%t --vlan-authority-journal-dir=/host/sonic-operator-vlan-journal --allow-breakout=%t --breakout-journal-dir=/host/sonic-operator-breakout-journal --allow-network-config=%t --network-journal-dir=/host/sonic-operator-network-journal --allow-frr-migration=%t --allow-traffic-policy=%t --allow-redundancy=%t --allow-artifacts=%t --artifact-reservation-v1=true%s%s
Restart=always
RestartSec=3
[Install]
WantedBy=multi-user.target
`, mounts, pre, o.BindAddress, o.Port, o.ReadOnly, o.VLANAuthority, o.Breakout, o.Network, o.FRRMigration, o.TrafficPolicy, o.Redundancy, o.Artifacts, hostFlags, extra)), nil
}
