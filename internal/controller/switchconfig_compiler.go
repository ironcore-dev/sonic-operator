// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Source kinds of the SwitchConfig compiler. Network kinds use the names of
// networkObjects; "Port" is SwitchInterface.
const (
	compileKindVLAN       = "VLAN"
	compileKindBreakout   = "PortBreakout"
	compileKindManagement = "Management"
	compileKindSystem     = "System"
)

// Reasons the compiler writes into the Compiled condition of source objects.
const (
	compiledReasonCompiled          = "Compiled"
	compiledReasonObserved          = "Observed"
	compiledReasonInvalid           = "InvalidConfiguration"
	compiledReasonApprovalRequired  = "ApprovalRequired"
	compiledReasonConflict          = "ConflictingClaim"
	compiledReasonDependencyMissing = "DependencyMissing"
	compiledReasonNotRepresentable  = "NotRepresentable"
	compiledReasonSecretUnavailable = "SecretUnavailable"
	compiledReasonTooLarge          = "SwitchConfigTooLarge"
	compiledReasonUnsupportedSchema = api.SwitchConfigReasonUnsupportedSchema
)

// compileOrder is the order in which kinds are compiled. Later kinds may
// depend on the compiled output of earlier kinds.
var compileOrder = []string{
	"FRRMigration", compileKindSystem, compileKindManagement, compileKindBreakout,
	"Port", "PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer",
	"VXLANTunnel", compileKindVLAN, "VLANVNI", "EVPN", "EVPNPeer", "DHCPRelay", "MLAG",
	"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding",
	"BufferPool", "BufferProfile", "BufferPG", "BufferQueue",
}

// compileSource is one device object that may contribute to a SwitchConfig.
type compileSource struct {
	Kind string
	Obj  client.Object
	// SubnetProduct is set by the SwitchConfig reconciler on a SwitchVLANVNI
	// that it verified as the product of an existing Subnet (see
	// verifySubnetMapping). Only such mappings can be selected by a
	// mappingSelector.
	SubnetProduct bool
}

// compileOutcome is the result for one source object.
type compileOutcome struct {
	Compiled bool   `json:"compiled"`
	Observed bool   `json:"observed,omitempty"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	// Mappings are the SwitchVLANVNIs that the mappingSelector of a compiled
	// SwitchEVPN or SwitchEVPNPeer selected into this generation, beyond its
	// mappingRefs, in the compiler's order. SwitchConfig delivery sends them
	// with the object (#147).
	Mappings []string `json:"mappings,omitempty"`
}

// compileResult is the deterministic output of compileSwitchConfig.
type compileResult struct {
	Spec api.SwitchConfigSpec
	// Secret holds the values for the keys that Spec references in the
	// switch's own Secret.
	Secret map[string][]byte
	// Outcomes is keyed by sourceID. Objects that are not configuration
	// sources (for example plain SwitchInterface inventory) have no outcome.
	Outcomes map[string]compileOutcome
}

func sourceID(kind, name string) string { return kind + "/" + name }

// secretResolver returns the value of one referenced Secret key. Errors must
// never carry Secret content.
type secretResolver func(ref api.HostSecretKeyReference) ([]byte, error)

// compileError carries the condition reason for an excluded object.
type compileError struct {
	reason string
	err    error
}

func (e *compileError) Error() string { return e.err.Error() }

func excluded(reason string, format string, args ...any) error {
	return &compileError{reason: reason, err: fmt.Errorf(format, args...)}
}

type vlanMembership struct {
	untagged *uint32
	tagged   map[uint32]bool
}

type compiler struct {
	resolve secretResolver
	result  compileResult
	claims  map[string]string
	sources map[string][]compileSource
	// collect makes claim record every claimant instead of refusing one, so a
	// first pass can find every contested target.
	collect   bool
	claimants map[string]map[string]bool

	frrMode      string
	system       *api.SwitchConfigSystem
	management   *api.SwitchConfigManagement
	breakouts    map[string]api.SwitchConfigBreakout
	ports        map[string]*api.SwitchConfigPort
	portFields   map[string]map[string]bool
	portChannels map[string]*api.SwitchConfigPortChannel
	membership   map[string]*vlanMembership
	vlans        map[uint32]*api.SwitchConfigVLAN
	vniObjects   map[string]*api.SwitchVLANVNISpec
	vrfs         map[string]bool
	l3           map[string]*api.SwitchConfigL3Interface
	routes       map[string]*api.SwitchConfigStaticRoute
	bgp          map[string]*api.SwitchConfigBGP
	bgpPeers     map[string]*api.SwitchConfigBGPPeer
	vxlan        *api.SwitchConfigVXLAN
	evpnCompiled bool
	evpnPeers    map[string]*api.SwitchConfigEVPNPeer
	// dropped holds selected mappings left out of the generation, with the
	// reason.
	dropped map[string]string
	// selected holds the mappings the mappingSelector of the EVPN object
	// being compiled selected into the generation (compileOutcome.Mappings).
	selected    []string
	mlag        *api.SwitchConfigMLAG
	acls        map[string]*api.SwitchConfigACLTable
	qosMaps     map[string]*api.SwitchConfigQoSMap
	schedulers  map[string]*api.SwitchConfigScheduler
	pools       map[string]*api.SwitchConfigBufferPool
	profiles    map[string]*api.SwitchConfigBufferProfile
	observed    map[string]map[string]bool
	observedAll map[string]bool
}

// compileSwitchConfig compiles the device objects of one switch into a
// SwitchConfig spec. It is a pure function of its input: the order of sources
// does not matter, and the same input always yields the same output. An
// object that cannot be compiled is left out and reported in Outcomes; it
// never blocks other objects.
func compileSwitchConfig(schemaVersion int32, sources []compileSource, resolve secretResolver) compileResult {
	// A target that more than one object claims is written by none of them,
	// as in the per-kind reconcilers: no object can prove it owns the target.
	// An object that is being deleted still holds its target until it is gone.
	// The first pass finds the claimants of every target, the second compiles.
	first := newCompiler(sources, resolve, true, nil)
	first.run(schemaVersion)
	c := newCompiler(sources, resolve, false, first.claimants)
	c.run(schemaVersion)
	// A selected mapping that one EVPN peer has no room for is left out of
	// the generation, but EVPN peers compiled before that peer may already
	// permit its route targets. Compile again with the mappings left out from
	// the start: they are not compiled at all, so no selector selects them
	// and an explicit mappingRefs entry that names one is skipped (see
	// addEVPNPeer). No peer then permits a route target of a VNI that is not
	// configured. Leaving mappings out only frees route targets, so no new
	// mapping is left out and this ends after one more pass; the loop is a
	// guard.
	for len(c.dropped) > 0 {
		again := newCompiler(sources, resolve, false, first.claimants)
		again.dropped = maps.Clone(c.dropped)
		again.run(schemaVersion)
		grew := len(again.dropped) > len(c.dropped)
		c = again
		if !grew {
			break
		}
	}
	return c.result
}

func newCompiler(sources []compileSource, resolve secretResolver, collect bool, claimants map[string]map[string]bool) *compiler {
	if claimants == nil {
		claimants = map[string]map[string]bool{}
	}
	c := &compiler{
		collect:      collect,
		claimants:    claimants,
		resolve:      resolve,
		result:       compileResult{Secret: map[string][]byte{}, Outcomes: map[string]compileOutcome{}},
		claims:       map[string]string{},
		sources:      map[string][]compileSource{},
		breakouts:    map[string]api.SwitchConfigBreakout{},
		ports:        map[string]*api.SwitchConfigPort{},
		portFields:   map[string]map[string]bool{},
		portChannels: map[string]*api.SwitchConfigPortChannel{},
		membership:   map[string]*vlanMembership{},
		vlans:        map[uint32]*api.SwitchConfigVLAN{},
		vniObjects:   map[string]*api.SwitchVLANVNISpec{},
		vrfs:         map[string]bool{},
		l3:           map[string]*api.SwitchConfigL3Interface{},
		routes:       map[string]*api.SwitchConfigStaticRoute{},
		bgp:          map[string]*api.SwitchConfigBGP{},
		bgpPeers:     map[string]*api.SwitchConfigBGPPeer{},
		evpnPeers:    map[string]*api.SwitchConfigEVPNPeer{},
		dropped:      map[string]string{},
		acls:         map[string]*api.SwitchConfigACLTable{},
		qosMaps:      map[string]*api.SwitchConfigQoSMap{},
		schedulers:   map[string]*api.SwitchConfigScheduler{},
		pools:        map[string]*api.SwitchConfigBufferPool{},
		profiles:     map[string]*api.SwitchConfigBufferProfile{},
		observed:     map[string]map[string]bool{},
		observedAll:  map[string]bool{},
	}
	for _, s := range sources {
		if s.Obj == nil || (!collect && !s.Obj.GetDeletionTimestamp().IsZero()) {
			continue
		}
		c.sources[s.Kind] = append(c.sources[s.Kind], s)
	}
	// A fixed order keeps the output independent of the order of the input.
	for kind := range c.sources {
		list := c.sources[kind]
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i].Obj, list[j].Obj
			ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
			if !ta.Equal(&tb) {
				return ta.Before(&tb)
			}
			return a.GetName() < b.GetName()
		})
	}
	return c
}

func (c *compiler) run(schemaVersion int32) {
	c.prepareFRRMode()
	for _, kind := range compileOrder {
		for _, s := range c.sources[kind] {
			c.compileOne(s)
		}
	}
	for name, reason := range c.dropped {
		if m := c.vniObjects[name]; m != nil {
			if v := c.vlans[m.VLANID]; v != nil {
				v.L2VNI = nil
			}
			delete(c.vniObjects, name)
		}
		c.result.Outcomes[sourceID("VLANVNI", name)] = compileOutcome{Reason: compiledReasonNotRepresentable, Message: "left out: " + reason}
	}
	// A mapping that an EVPN object selected and a later one left out of the
	// generation is not part of it.
	for id, o := range c.result.Outcomes {
		if len(o.Mappings) == 0 {
			continue
		}
		o.Mappings = slices.DeleteFunc(o.Mappings, func(name string) bool { return c.dropped[name] != "" })
		if len(o.Mappings) == 0 {
			o.Mappings = nil
		}
		c.result.Outcomes[id] = o
	}
	c.result.Spec = c.assemble(schemaVersion)
}

func (c *compiler) compileOne(s compileSource) {
	id := sourceID(s.Kind, s.Obj.GetName())
	var (
		outcome compileOutcome
		err     error
	)
	switch s.Kind {
	case "Port":
		outcome, err = c.compilePort(s.Obj.(*api.SwitchInterface))
		if err == nil && outcome.Reason == "" {
			return // inventory only: not a configuration source
		}
	case compileKindVLAN:
		outcome, err = c.compileVLAN(s.Obj.(*api.SwitchVLAN))
	case compileKindBreakout:
		outcome, err = c.compileBreakout(s.Obj.(*api.SwitchPortBreakout))
	case compileKindManagement:
		outcome, err = c.compileManagement(s.Obj.(*api.SwitchManagement))
	case compileKindSystem:
		outcome, err = c.compileSystem(s.Obj.(*api.SwitchSystem))
	default:
		c.selected = nil
		outcome, err = c.compileNetwork(s.Kind, s.Obj)
		if err == nil && outcome.Compiled && (s.Kind == "EVPN" || s.Kind == "EVPNPeer") && len(c.selected) > 0 {
			outcome.Mappings = slices.Clone(c.selected)
		}
	}
	if err != nil {
		reason := compiledReasonInvalid
		var ce *compileError
		if errors.As(err, &ce) {
			reason = ce.reason
		}
		outcome = compileOutcome{Reason: reason, Message: err.Error()}
	}
	c.result.Outcomes[id] = outcome
}

func compiledOutcome() compileOutcome {
	return compileOutcome{Compiled: true, Reason: compiledReasonCompiled, Message: "Included in the switch's SwitchConfig"}
}

func observedOutcome() compileOutcome {
	return compileOutcome{Compiled: true, Observed: true, Reason: compiledReasonObserved, Message: "Included in the switch's SwitchConfig as observed, never changed"}
}

// claim reserves a target for one source. It is refused when any other
// source, including one that is being deleted, claims the same target.
func (c *compiler) claim(key, id string) error {
	if c.collect {
		if c.claimants[key] == nil {
			c.claimants[key] = map[string]bool{}
		}
		c.claimants[key][id] = true
		return nil
	}
	others := make([]string, 0, len(c.claimants[key]))
	for other := range c.claimants[key] {
		if other != id {
			others = append(others, other)
		}
	}
	if len(others) > 0 {
		sort.Strings(others)
		return excluded(compiledReasonConflict, "target %q is also claimed by %s", key, strings.Join(others, ", "))
	}
	if owner, ok := c.claims[key]; ok && owner != id {
		return excluded(compiledReasonConflict, "target %q is already claimed by %s", key, owner)
	}
	return nil
}

func (c *compiler) commitClaim(key, id string) { c.claims[key] = id }

func (c *compiler) observe(table, key string) {
	if key == "" {
		c.observedAll[table] = true
		return
	}
	if c.observed[table] == nil {
		c.observed[table] = map[string]bool{}
	}
	c.observed[table][key] = true
}

func (c *compiler) port(name string) *api.SwitchConfigPort {
	p := c.ports[name]
	if p == nil {
		p = &api.SwitchConfigPort{Name: name}
		c.ports[name] = p
	}
	return p
}

func (c *compiler) vlan(id uint32) *api.SwitchConfigVLAN {
	v := c.vlans[id]
	if v == nil {
		v = &api.SwitchConfigVLAN{ID: id}
		c.vlans[id] = v
	}
	return v
}

func (c *compiler) ensureSystem() *api.SwitchConfigSystem {
	if c.system == nil {
		c.system = &api.SwitchConfigSystem{}
	}
	return c.system
}

// prepareFRRMode fixes the switch's routing framework before any BGP object is
// compiled. Only an approved, managed FRRMigration decides it: the BGP
// reconciler never writes the routing configuration mode, so a Traditional
// SwitchBGP alone does not claim it.
func (c *compiler) prepareFRRMode() {
	for _, s := range c.sources["FRRMigration"] {
		m := s.Obj.(*api.SwitchFRRMigration)
		if m.Spec.ManagementPolicy != api.NetworkManagementPolicyManage {
			continue
		}
		if _, _, err := networkDesired("FRRMigration", m); err != nil {
			continue
		}
		if frrMigrationApproved(m) == nil {
			c.frrMode = m.Spec.Mode
			return
		}
	}
}

// frrMigrationApproved applies the approval gate of approveNetworkFRRMigration
// to the status the FRRMigration reconciler last published for the current
// generation: the migration has converged, or the user approved exactly the
// observed eligible preflight with approvedDigest. A managed migration that
// fails the gate is not compiled, so the compiled routing framework never
// changes without the approval the per-kind reconciler requires.
func frrMigrationApproved(m *api.SwitchFRRMigration) error {
	st := m.Status
	var observed struct {
		PreflightEligible bool   `json:"preflightEligible"`
		AdoptionDigest    string `json:"adoptionDigest"`
		Mode              string `json:"mode"`
		Classification    string `json:"classification"`
	}
	if st.ObservedGeneration != m.Generation || len(st.Observed.Raw) == 0 ||
		json.Unmarshal(st.Observed.Raw, &observed) != nil || observed.Mode != m.Spec.Mode {
		return excluded(compiledReasonApprovalRequired, "FRR migration requires an observed preflight for the current generation")
	}
	if st.Exists && st.ConfigurationVerified && (st.PersistenceVerified || (observed.Classification == "migration-complete" && st.RuntimeVerified)) {
		return nil
	}
	if !observed.PreflightEligible {
		return excluded(compiledReasonApprovalRequired, "FRR migration requires an eligible observed preflight")
	}
	if !networkDigest.MatchString(m.Spec.ApprovedDigest) || m.Spec.ApprovedDigest != observed.AdoptionDigest {
		return excluded(compiledReasonApprovalRequired, "FRR migration approvedDigest must match the current observed adoptionDigest")
	}
	return nil
}

func canonicalIP(s string) string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	return a.String()
}

func sortedStrings[T ~string](values []T) []T {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

func vlanRanges(ids map[uint32]bool) []api.VLANRange {
	sorted := make([]uint32, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	var out []api.VLANRange
	for i := 0; i < len(sorted); {
		j := i
		for j+1 < len(sorted) && sorted[j+1] == sorted[j]+1 {
			j++
		}
		if i == j {
			out = append(out, api.VLANRange(strconv.FormatUint(uint64(sorted[i]), 10)))
		} else {
			out = append(out, api.VLANRange(fmt.Sprintf("%d-%d", sorted[i], sorted[j])))
		}
		i = j + 1
	}
	return out
}

func toInt64(v *uint64) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

func ptrTo[T any](v T) *T { return &v }

// compilePort compiles the owned fields of a SwitchInterface. Speed, MTU and
// FEC are owned under managementPolicy Manage; the admin state is owned only
// with the manage-admin-state annotation, as for the SwitchInterface
// reconciler. Every owned PORT field is listed as a shared-key field.
func (c *compiler) compilePort(i *api.SwitchInterface) (compileOutcome, error) {
	id := sourceID("Port", i.Name)
	if i.Spec.SwitchRef == nil {
		return compileOutcome{}, nil
	}
	manageAdmin := i.Annotations[interfaceManageAdminAnnotation] == "true"
	hasFields := i.Spec.Speed != nil || i.Spec.MTU != nil || i.Spec.FEC != ""
	if !manageAdmin && !hasFields {
		return compileOutcome{}, nil
	}
	name := i.Spec.NativeName
	if len(name) > 32 || !networkEthernet.MatchString(name) {
		return compileOutcome{}, fmt.Errorf("port configuration requires a canonical Ethernet nativeName")
	}
	key := "Port|" + name
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	fields := map[string]bool{}
	port := api.SwitchConfigPort{Name: name}
	if hasFields {
		req, _, err := networkDesired("Port", i)
		if err != nil {
			return compileOutcome{}, err
		}
		var spec api.SwitchInterfaceSpec
		if err := json.Unmarshal(req.Spec, &spec); err != nil {
			return compileOutcome{}, err
		}
		if spec.ManagementPolicy == api.NetworkManagementPolicyManage {
			if spec.Speed != nil {
				port.Speed, fields["speed"] = ptrTo(*spec.Speed), true
			}
			if spec.MTU != nil {
				port.MTU, fields["mtu"] = ptrTo(*spec.MTU), true
			}
			if spec.FEC != "" {
				port.FEC, fields["fec"] = spec.FEC, true
			}
		}
	}
	if manageAdmin {
		if i.Spec.AdminState != api.AdminStateUp && i.Spec.AdminState != api.AdminStateDown {
			return compileOutcome{}, fmt.Errorf("managed admin state must be Up or Down")
		}
		port.AdminState, fields["admin_status"] = i.Spec.AdminState, true
	}
	c.commitClaim(key, id)
	if len(fields) == 0 {
		c.observe("PORT", name)
		return observedOutcome(), nil
	}
	p := c.port(name)
	p.AdminState, p.Speed, p.MTU, p.FEC = port.AdminState, port.Speed, port.MTU, port.FEC
	c.portFields[name] = fields
	return compiledOutcome(), nil
}

func (c *compiler) compileVLAN(v *api.SwitchVLAN) (compileOutcome, error) {
	id := sourceID(compileKindVLAN, v.Name)
	if v.Spec.VLANID < 1 || v.Spec.VLANID > 4094 {
		return compileOutcome{}, fmt.Errorf("SwitchVLAN requires a VLAN ID in 1-4094")
	}
	policy := v.Spec.ManagementPolicy
	if policy == "" {
		policy = api.VLANManagementPolicyObserve
	}
	if policy != api.VLANManagementPolicyObserve && policy != api.VLANManagementPolicyManage {
		return compileOutcome{}, fmt.Errorf("invalid management policy %q", policy)
	}
	if p := v.Spec.ReconcilePolicy; p != "" && p != api.VLANReconcilePolicyAdditive && p != api.VLANReconcilePolicyOwned && p != api.VLANReconcilePolicyAuthoritative {
		return compileOutcome{}, fmt.Errorf("invalid reconcile policy %q", p)
	}
	seen := map[string]bool{}
	for _, m := range v.Spec.Members {
		if len(m.InterfaceName) > 32 || (!networkEthernet.MatchString(m.InterfaceName) && !networkPortChannel.MatchString(m.InterfaceName)) || seen[m.InterfaceName] {
			return compileOutcome{}, fmt.Errorf("invalid or duplicate member %q", m.InterfaceName)
		}
		if m.TaggingMode != "tagged" && m.TaggingMode != "untagged" {
			return compileOutcome{}, fmt.Errorf("invalid tagging mode %q", m.TaggingMode)
		}
		seen[m.InterfaceName] = true
	}
	key := "VLAN|" + strconv.FormatUint(uint64(v.Spec.VLANID), 10)
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	vlanName := "Vlan" + strconv.FormatUint(uint64(v.Spec.VLANID), 10)
	if policy == api.VLANManagementPolicyObserve {
		c.commitClaim(key, id)
		c.observe("VLAN", vlanName)
		return observedOutcome(), nil
	}
	if v.Spec.ReconcilePolicy == api.VLANReconcilePolicyAuthoritative {
		// The authoritative reconciler removes members it does not declare.
		// In the SwitchConfig model every key absent from spec and ownership
		// is foreign and never changed, so compiling the VLAN like an
		// Additive one would silently drop that removal.
		return compileOutcome{}, excluded(compiledReasonNotRepresentable,
			"reconcilePolicy Authoritative removes undeclared members, which schema version 1 cannot express: undeclared keys are foreign and never changed")
	}
	for _, m := range v.Spec.Members {
		if strings.HasPrefix(m.InterfaceName, "PortChannel") && c.portChannels[m.InterfaceName] == nil {
			return compileOutcome{}, excluded(compiledReasonNotRepresentable, "member %s is not a managed SwitchPortChannel on this switch", m.InterfaceName)
		}
		if mem := c.membership[m.InterfaceName]; m.TaggingMode == "untagged" && mem != nil && mem.untagged != nil {
			return compileOutcome{}, excluded(compiledReasonConflict, "%s already has untagged VLAN %d", m.InterfaceName, *mem.untagged)
		}
	}
	c.commitClaim(key, id)
	c.vlan(v.Spec.VLANID)
	for _, m := range v.Spec.Members {
		mem := c.membership[m.InterfaceName]
		if mem == nil {
			mem = &vlanMembership{tagged: map[uint32]bool{}}
			c.membership[m.InterfaceName] = mem
		}
		if m.TaggingMode == "untagged" {
			mem.untagged = ptrTo(v.Spec.VLANID)
		} else {
			mem.tagged[v.Spec.VLANID] = true
		}
	}
	return compiledOutcome(), nil
}

func (c *compiler) compileBreakout(b *api.SwitchPortBreakout) (compileOutcome, error) {
	id := sourceID(compileKindBreakout, b.Name)
	if len(b.Spec.Port) > 32 || !networkEthernet.MatchString(b.Spec.Port) || b.Spec.Mode == "" || len(b.Spec.Mode) > 128 {
		return compileOutcome{}, fmt.Errorf("breakout requires a canonical Ethernet parent and a mode")
	}
	policy := b.Spec.ManagementPolicy
	if policy == "" {
		policy = api.BreakoutManagementPolicyObserve
	}
	if policy != api.BreakoutManagementPolicyObserve && policy != api.BreakoutManagementPolicyManage {
		return compileOutcome{}, fmt.Errorf("invalid management policy %q", policy)
	}
	key := "PortBreakout|" + b.Spec.Port
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	c.commitClaim(key, id)
	if policy == api.BreakoutManagementPolicyObserve {
		c.observe("BREAKOUT_CFG", b.Spec.Port)
		return observedOutcome(), nil
	}
	admin := b.Spec.ChildAdminState
	if admin == "" {
		admin = api.AdminStateDown // the API default, as in the breakout reconciler
	}
	if admin != api.AdminStateUp && admin != api.AdminStateDown {
		return compileOutcome{}, fmt.Errorf("invalid child admin state %q", admin)
	}
	c.breakouts[b.Spec.Port] = api.SwitchConfigBreakout{Port: b.Spec.Port, Mode: b.Spec.Mode, ChildAdminState: admin}
	return compiledOutcome(), nil
}

func hostPolicy(common api.NetworkResourceSpec) (api.NetworkManagementPolicy, error) {
	switch common.ManagementPolicy {
	case "", api.NetworkManagementPolicyObserve:
		return api.NetworkManagementPolicyObserve, nil
	case api.NetworkManagementPolicyManage:
		return api.NetworkManagementPolicyManage, nil
	}
	return "", fmt.Errorf("invalid managementPolicy")
}

func (c *compiler) compileManagement(m *api.SwitchManagement) (compileOutcome, error) {
	id := sourceID(compileKindManagement, m.Name)
	policy, err := hostPolicy(m.Spec.NetworkResourceSpec)
	if err != nil {
		return compileOutcome{}, err
	}
	desired := host.Management{Interface: m.Spec.Interface, MAC: m.Spec.MAC}
	if desired.Interface == "" {
		desired.Interface = "eth0"
	}
	for _, a := range m.Spec.Addresses {
		desired.Addresses = append(desired.Addresses, host.Address{Prefix: string(a.Prefix), Gateway: string(a.Gateway)})
	}
	if err := host.ValidateManagement(desired); err != nil {
		return compileOutcome{}, fmt.Errorf("invalid management configuration")
	}
	// The HostReconciler defaults the commit-confirm deadline to 120 seconds
	// and the agent accepts 30 to 600.
	rollback := m.Spec.RollbackSeconds
	if rollback == 0 {
		rollback = 120
	}
	if rollback < 30 || rollback > 600 {
		return compileOutcome{}, fmt.Errorf("rollbackSeconds must be between 30 and 600")
	}
	key := "Management|" + desired.Interface
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	c.commitClaim(key, id)
	if policy == api.NetworkManagementPolicyObserve {
		for _, a := range m.Spec.Addresses {
			c.observe("MGMT_INTERFACE", desired.Interface+"|"+string(a.Prefix))
		}
		return observedOutcome(), nil
	}
	out := &api.SwitchConfigManagement{Interface: desired.Interface, MAC: m.Spec.MAC, RollbackSeconds: int32(rollback)}
	out.Addresses = slices.Clone(m.Spec.Addresses)
	slices.SortFunc(out.Addresses, func(a, b api.ManagementAddress) int { return strings.Compare(string(a.Prefix), string(b.Prefix)) })
	c.management = out
	return compiledOutcome(), nil
}

// compileSystem resolves referenced Secret values into the switch's own
// Secret and refers to them by key.
func (c *compiler) compileSystem(s *api.SwitchSystem) (compileOutcome, error) {
	id := sourceID(compileKindSystem, s.Name)
	policy, err := hostPolicy(s.Spec.NetworkResourceSpec)
	if err != nil {
		return compileOutcome{}, err
	}
	if s.Spec.NTP == nil && s.Spec.SNMP == nil {
		return compileOutcome{}, fmt.Errorf("at least one system setting is required")
	}
	key := "System"
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	if policy == api.NetworkManagementPolicyObserve {
		desired := host.System{}
		if s.Spec.NTP != nil {
			desired.NTP = &host.NTP{Servers: s.Spec.NTP.Servers, AdminState: s.Spec.NTP.AdminState, DHCP: s.Spec.NTP.DHCP, ServerRole: s.Spec.NTP.ServerRole, SourceInterface: s.Spec.NTP.SourceInterface}
			if err := host.ValidateSystem(desired); err != nil {
				return compileOutcome{}, fmt.Errorf("invalid NTP configuration")
			}
			c.observe("NTP", "global")
			c.observe("NTP_SERVER", "")
		}
		if s.Spec.SNMP != nil {
			c.observe("SNMP", "")
			c.observe("SNMP_COMMUNITY", "")
		}
		c.commitClaim(key, id)
		return observedOutcome(), nil
	}
	desired := host.System{}
	out := &api.SwitchConfigSystem{}
	secret := map[string][]byte{}
	if n := s.Spec.NTP; n != nil {
		desired.NTP = &host.NTP{Servers: append([]string{}, n.Servers...), AdminState: n.AdminState, DHCP: n.DHCP, ServerRole: n.ServerRole, SourceInterface: n.SourceInterface}
		if m := n.MakeStep; m != nil {
			desired.NTP.MakeStep = &host.NTPMakeStep{ThresholdSeconds: m.ThresholdSeconds, Limit: m.Limit}
		}
		ntp := n.DeepCopy()
		ntp.Servers = sortedStrings(ntp.Servers)
		if ntp.Servers == nil {
			ntp.Servers = []string{}
		}
		out.NTP = ntp
	}
	if n := s.Spec.SNMP; n != nil {
		desired.SNMP = &host.SNMP{Location: n.Location, Contact: n.Contact}
		snmp := &api.SwitchConfigSNMP{Location: n.Location, Contact: n.Contact}
		if n.CommunitySecretRef != nil {
			value, err := c.secret(*n.CommunitySecretRef)
			if err != nil {
				return compileOutcome{}, err
			}
			desired.SNMP.Community = host.Credential(value)
			snmp.CommunitySecretKey = "snmp-community"
			secret[string(snmp.CommunitySecretKey)] = value
		}
		for _, u := range n.Users {
			user := host.SNMPUser{Name: u.Name, SecurityLevel: u.SecurityLevel, AuthProtocol: u.AuthProtocol, PrivProtocol: u.PrivProtocol}
			if user.SecurityLevel == "" {
				user.SecurityLevel = host.SNMPAuthPriv
			}
			if user.AuthProtocol == "" {
				user.AuthProtocol = "SHA"
			}
			out := api.SwitchConfigSNMPUser{Name: u.Name, SecurityLevel: user.SecurityLevel, AuthProtocol: user.AuthProtocol}
			value, err := c.secret(u.AuthPasswordSecretRef)
			if err != nil {
				return compileOutcome{}, err
			}
			user.AuthPassword = host.Credential(value)
			out.AuthPasswordSecretKey = api.SwitchSecretKey("snmp-" + u.Name + "-auth")
			secret[string(out.AuthPasswordSecretKey)] = value
			if user.SecurityLevel == host.SNMPAuthPriv {
				if user.PrivProtocol == "" {
					user.PrivProtocol = "AES"
				}
				if u.PrivPasswordSecretRef == nil {
					return compileOutcome{}, fmt.Errorf("authPriv requires privPasswordSecretRef")
				}
				value, err := c.secret(*u.PrivPasswordSecretRef)
				if err != nil {
					return compileOutcome{}, err
				}
				user.PrivPassword = host.Credential(value)
				out.PrivProtocol = user.PrivProtocol
				out.PrivPasswordSecretKey = api.SwitchSecretKey("snmp-" + u.Name + "-priv")
				secret[string(out.PrivPasswordSecretKey)] = value
			}
			desired.SNMP.Users = append(desired.SNMP.Users, user)
			snmp.Users = append(snmp.Users, out)
		}
		slices.SortFunc(snmp.Users, func(a, b api.SwitchConfigSNMPUser) int { return strings.Compare(a.Name, b.Name) })
		out.SNMP = snmp
	}
	if err := host.ValidateSystem(desired); err != nil {
		return compileOutcome{}, fmt.Errorf("invalid system configuration")
	}
	c.commitClaim(key, id)
	sys := c.ensureSystem()
	sys.NTP, sys.SNMP = out.NTP, out.SNMP
	for k, v := range secret {
		c.result.Secret[k] = v
	}
	return compiledOutcome(), nil
}

func (c *compiler) secret(ref api.HostSecretKeyReference) ([]byte, error) {
	if c.resolve == nil {
		return nil, excluded(compiledReasonSecretUnavailable, "referenced Secret key could not be resolved")
	}
	value, err := c.resolve(ref)
	if err != nil || len(value) == 0 {
		return nil, excluded(compiledReasonSecretUnavailable, "referenced Secret key %s/%s[%s] could not be resolved", ref.Namespace, ref.Name, ref.Key)
	}
	return value, nil
}

// observedKey names the native table and key that an Observe object reports.
func observedKey(kind string, spec any, target string) (string, string) {
	switch s := spec.(type) {
	case *api.SwitchL3InterfaceSpec:
		switch {
		case strings.HasPrefix(s.Name, "PortChannel"):
			return "PORTCHANNEL_INTERFACE", s.Name
		case strings.HasPrefix(s.Name, "Vlan"):
			return "VLAN_INTERFACE", s.Name
		case strings.HasPrefix(s.Name, "Loopback"):
			return "LOOPBACK_INTERFACE", s.Name
		}
		return "INTERFACE", s.Name
	case *api.SwitchStaticRouteSpec:
		return "STATIC_ROUTE", string(s.VRF) + "|" + string(s.Prefix)
	case *api.SwitchBGPPeerSpec:
		return "BGP_NEIGHBOR", string(s.VRF) + "|" + canonicalIP(string(s.Address))
	case *api.SwitchDHCPRelaySpec:
		return "DHCP_RELAY", "Vlan" + strconv.FormatUint(uint64(s.VLANID), 10)
	case *api.SwitchQoSMapSpec:
		table := map[string]string{"DSCPToTC": "DSCP_TO_TC_MAP", "Dot1pToTC": "DOT1P_TO_TC_MAP", "TCToQueue": "TC_TO_QUEUE_MAP", "TCToPriorityGroup": "TC_TO_PRIORITY_GROUP_MAP"}[s.Type]
		return table, string(s.Name)
	case *api.SwitchBufferPGSpec:
		return "BUFFER_PG", s.InterfaceName + "|" + s.Range
	case *api.SwitchBufferQueueSpec:
		return "BUFFER_QUEUE", s.InterfaceName + "|" + s.Range
	case *api.SwitchVLANVNISpec:
		return "VXLAN_TUNNEL_MAP", fmt.Sprintf("%s|map_%d_Vlan%d", s.Tunnel, s.VNI, s.VLANID)
	case *api.SwitchEVPNPeerSpec:
		return "BGP_NEIGHBOR_AF", "default|" + string(s.Address) + "|l2vpn_evpn"
	}
	table := map[string]string{
		"PortChannel": "PORTCHANNEL", "VRF": "VRF", "BGP": "BGP_GLOBALS", "FRRMigration": "DEVICE_METADATA",
		"ACLPolicy": "ACL_TABLE", "ACLBinding": "ACL_TABLE", "Scheduler": "SCHEDULER", "QoSBinding": "PORT_QOS_MAP",
		"BufferPool": "BUFFER_POOL", "BufferProfile": "BUFFER_PROFILE", "MLAG": "MCLAG_DOMAIN",
		"VXLANTunnel": "VXLAN_TUNNEL", "EVPN": "BGP_GLOBALS_AF",
	}[kind]
	switch kind {
	case "FRRMigration":
		return table, "localhost"
	case "EVPN":
		return table, "default|l2vpn_evpn"
	}
	return table, target
}

// newNetworkSpec returns an empty typed spec for a network kind.
func newNetworkSpec(kind string) (any, error) {
	obj, _, err := networkObjects(kind)
	if err != nil {
		return nil, err
	}
	spec, _, _ := networkFields(obj)
	return spec, nil
}

// compileNetwork validates and defaults a network object exactly as the
// per-kind NetworkReconciler does (networkDesired), then maps the normalized
// request into the SwitchConfig model.
func (c *compiler) compileNetwork(kind string, obj client.Object) (compileOutcome, error) {
	id := sourceID(kind, obj.GetName())
	req, target, err := networkDesired(kind, obj)
	if err != nil {
		return compileOutcome{}, err
	}
	spec, err := newNetworkSpec(kind)
	if err != nil {
		return compileOutcome{}, err
	}
	if err := json.Unmarshal(req.Spec, spec); err != nil {
		return compileOutcome{}, err
	}
	key := kind + "|" + target
	if err := c.claim(key, id); err != nil {
		return compileOutcome{}, err
	}
	_, _, common := networkFields(obj)
	if common.ManagementPolicy != api.NetworkManagementPolicyManage {
		c.commitClaim(key, id)
		table, k := observedKey(kind, spec, target)
		c.observe(table, k)
		return observedOutcome(), nil
	}
	if err := c.addNetwork(kind, obj, spec); err != nil {
		return compileOutcome{}, err
	}
	c.commitClaim(key, id)
	return compiledOutcome(), nil
}

//nolint:gocyclo // One case per network kind.
func (c *compiler) addNetwork(kind string, obj client.Object, spec any) error {
	switch s := spec.(type) {
	case *api.SwitchFRRMigrationSpec:
		if err := frrMigrationApproved(obj.(*api.SwitchFRRMigration)); err != nil {
			return err
		}
		if c.frrMode != "" && c.frrMode != s.Mode {
			return excluded(compiledReasonConflict, "FRR mode %s conflicts with %s", s.Mode, c.frrMode)
		}
		c.frrMode = s.Mode
	case *api.SwitchPortChannelSpec:
		if len(s.Members) > 64 {
			return excluded(compiledReasonNotRepresentable, "a port channel has at most 64 members in schema version 1")
		}
		for _, m := range s.Members {
			for _, pc := range c.portChannels {
				if slices.Contains(pc.Members, m) {
					return excluded(compiledReasonConflict, "%s is already a member of %s", m, pc.Name)
				}
			}
		}
		c.portChannels[s.Name] = &api.SwitchConfigPortChannel{
			Name: s.Name, Members: sortedStrings(s.Members), MinLinks: ptrTo(s.MinLinks), LACPMode: s.LACPMode,
			FastRate: ptrTo(s.FastRate), MTU: ptrTo(s.MTU), AdminState: s.AdminState,
		}
	case *api.SwitchVRFSpec:
		c.vrfs[s.Name] = true
	case *api.SwitchL3InterfaceSpec:
		c.l3[s.Name] = &api.SwitchConfigL3Interface{Name: s.Name, VRF: s.VRF, Addresses: sortedStrings(s.Addresses)}
	case *api.SwitchStaticRouteSpec:
		hops := slices.Clone(s.NextHops)
		slices.SortFunc(hops, func(a, b api.StaticRouteNextHop) int { return strings.Compare(string(a.Address), string(b.Address)) })
		c.routes[string(s.VRF)+"|"+string(s.Prefix)] = &api.SwitchConfigStaticRoute{VRF: s.VRF, Prefix: s.Prefix, NextHops: hops}
	case *api.SwitchBGPSpec:
		mode := s.Mode
		if mode == "" {
			mode = "Unified"
		}
		if c.frrMode != "" && mode != c.frrMode {
			return excluded(compiledReasonConflict, "BGP mode %s conflicts with FRR mode %s", mode, c.frrMode)
		}
		c.bgp[string(s.VRF)] = &api.SwitchConfigBGP{VRF: s.VRF, LocalASN: s.LocalASN, RouterID: s.RouterID, Prefixes: sortedStrings(s.Prefixes)}
	case *api.SwitchBGPPeerSpec:
		if err := c.checkSharedNeighbor(s); err != nil {
			return err
		}
		c.bgpPeers[string(s.VRF)+"|"+canonicalIP(string(s.Address))] = &api.SwitchConfigBGPPeer{
			VRF: s.VRF, Address: s.Address, RemoteASN: s.RemoteASN, LocalAddress: s.LocalAddress,
			AddressFamilies: sortedStrings(s.AddressFamilies), AdminState: s.AdminState, MaxPrefixes: ptrTo(s.MaxPrefixes),
			ImportPrefixes: sortedStrings(s.ImportPrefixes),
		}
	case *api.SwitchVXLANTunnelSpec:
		if c.vxlan != nil {
			return excluded(compiledReasonConflict, "the switch already has VXLAN tunnel %s", c.vxlan.TunnelName)
		}
		c.vxlan = &api.SwitchConfigVXLAN{TunnelName: s.Name, SourceAddress: s.SourceAddress, EVPNNVO: s.EVPNNVO, EVPNAdminState: api.AdminStateDown}
	case *api.SwitchVLANVNISpec:
		return c.addVLANVNI(obj.GetName(), s)
	case *api.SwitchEVPNSpec:
		return c.addEVPN(s)
	case *api.SwitchEVPNPeerSpec:
		return c.addEVPNPeer(s)
	case *api.SwitchDHCPRelaySpec:
		return c.addDHCPRelay(s)
	case *api.SwitchMLAGSpec:
		if c.mlag != nil {
			return excluded(compiledReasonConflict, "the switch already has MLAG domain %d", c.mlag.DomainID)
		}
		c.mlag = &api.SwitchConfigMLAG{
			DomainID: s.DomainID, LocalAddress: s.LocalAddress, PeerAddress: s.PeerAddress, PeerLink: s.PeerLink,
			Members: sortedStrings(s.Members), KeepaliveInterval: s.KeepaliveInterval, SessionTimeout: s.SessionTimeout,
		}
	case *api.SwitchACLPolicySpec:
		rules := slices.Clone(s.Rules)
		if rules == nil {
			rules = []api.ACLRule{}
		}
		slices.SortFunc(rules, func(a, b api.ACLRule) int { return strings.Compare(string(a.Name), string(b.Name)) })
		c.acls[string(s.Name)] = &api.SwitchConfigACLTable{Name: s.Name, Family: s.Family, Stage: "Ingress", DefaultAction: s.DefaultAction, Rules: rules}
	case *api.SwitchACLBindingSpec:
		table := c.acls[string(s.Policy)]
		if table == nil {
			return excluded(compiledReasonDependencyMissing, "ACL policy %s is not a managed SwitchACLPolicy on this switch", s.Policy)
		}
		if len(table.Interfaces) != 0 {
			return excluded(compiledReasonConflict, "ACL policy %s is already bound", s.Policy)
		}
		table.Interfaces = sortedStrings(s.Interfaces)
	case *api.SwitchQoSMapSpec:
		entries := slices.Clone(s.Entries)
		slices.SortFunc(entries, func(a, b api.QoSMapEntry) int { return int(a.From) - int(b.From) })
		name := string(s.Name)
		if m := c.qosMaps[name]; m != nil {
			return excluded(compiledReasonNotRepresentable, "QoS map name %s is already used by a %s map", name, m.Type)
		}
		c.qosMaps[name] = &api.SwitchConfigQoSMap{Name: s.Name, Type: s.Type, Entries: entries}
	case *api.SwitchSchedulerSpec:
		c.schedulers[string(s.Name)] = &api.SwitchConfigScheduler{
			Name: s.Name, Algorithm: s.Algorithm, Weight: s.Weight, MeterType: s.MeterType,
			CommittedRate: toInt64(s.CommittedRate), PeakRate: toInt64(s.PeakRate), CommittedBurst: toInt64(s.CommittedBurst), PeakBurst: toInt64(s.PeakBurst),
		}
	case *api.SwitchQoSBindingSpec:
		queues := slices.Clone(s.Queues)
		slices.SortFunc(queues, func(a, b api.QoSQueueBinding) int { return int(a.Index) - int(b.Index) })
		if len(queues) > 16 {
			return excluded(compiledReasonNotRepresentable, "a port binds at most 16 queues in schema version 1")
		}
		c.port(s.InterfaceName).QoS = &api.SwitchConfigPortQoS{DSCPToTC: s.DSCPToTC, Dot1pToTC: s.Dot1pToTC, TCToQueue: s.TCToQueue, TCToPriorityGroup: s.TCToPriorityGroup, Queues: queues}
	case *api.SwitchBufferPoolSpec:
		c.pools[string(s.Name)] = &api.SwitchConfigBufferPool{Name: s.Name, Type: s.Type, Mode: s.Mode, Size: int64(*s.Size), Xoff: toInt64(s.Xoff)}
	case *api.SwitchBufferProfileSpec:
		c.profiles[string(s.Name)] = &api.SwitchConfigBufferProfile{
			Name: s.Name, Pool: s.Pool, Size: int64(*s.Size), DynamicThreshold: s.DynamicThreshold, StaticThreshold: toInt64(s.StaticThreshold),
			Xon: toInt64(s.Xon), Xoff: toInt64(s.Xoff), XonOffset: toInt64(s.XonOffset),
		}
	case *api.SwitchBufferPGSpec:
		// Check before c.port, so an excluded binding adds no port entry.
		if p := c.ports[s.InterfaceName]; p != nil && p.Buffers != nil && len(p.Buffers.PriorityGroups) >= 8 {
			return excluded(compiledReasonNotRepresentable, "a port binds at most 8 priority group ranges in schema version 1")
		}
		p := c.port(s.InterfaceName)
		if p.Buffers == nil {
			p.Buffers = &api.SwitchConfigPortBuffers{}
		}
		p.Buffers.PriorityGroups = append(p.Buffers.PriorityGroups, api.SwitchConfigPriorityGroupBuffer{Range: s.Range, Profile: s.Profile})
	case *api.SwitchBufferQueueSpec:
		if p := c.ports[s.InterfaceName]; p != nil && p.Buffers != nil && len(p.Buffers.Queues) >= 16 {
			return excluded(compiledReasonNotRepresentable, "a port binds at most 16 queue ranges in schema version 1")
		}
		p := c.port(s.InterfaceName)
		if p.Buffers == nil {
			p.Buffers = &api.SwitchConfigPortBuffers{}
		}
		p.Buffers.Queues = append(p.Buffers.Queues, api.SwitchConfigQueueBuffer{Range: s.Range, Profile: s.Profile})
	default:
		return fmt.Errorf("unsupported network kind %q", kind)
	}
	return nil
}

// checkSharedNeighbor applies the NetworkReconciler rule for a BGP neighbor
// that is shared with a SwitchEVPNPeer: both agree on ASN and local address,
// and the neighbor is Up only with a managed, explicit EVPN policy.
func (c *compiler) checkSharedNeighbor(s *api.SwitchBGPPeerSpec) error {
	for _, src := range c.sources["EVPNPeer"] {
		evpn := src.Obj.(*api.SwitchEVPNPeer)
		ereq, _, err := networkDesired("EVPNPeer", evpn)
		if err != nil {
			continue
		}
		var e api.SwitchEVPNPeerSpec
		if err := json.Unmarshal(ereq.Spec, &e); err != nil {
			continue
		}
		if s.VRF != e.VRF || canonicalIP(string(s.Address)) != string(e.Address) {
			continue
		}
		if canonicalIP(string(s.LocalAddress)) != string(e.LocalAddress) || s.RemoteASN != e.RemoteASN {
			return excluded(compiledReasonConflict, "SwitchEVPNPeer %s disagrees on the shared neighbor's ASN or localAddress", evpn.Name)
		}
		if s.AdminState != api.AdminStateDown && ((len(e.MappingRefs) == 0 && e.Role != "Transit" && !c.selectsAnyMapping(e.MappingSelector)) || evpn.Spec.ManagementPolicy != api.NetworkManagementPolicyManage) {
			return excluded(compiledReasonDependencyMissing, "shared BGP neighbor requires managed explicit EVPN policy before activation")
		}
	}
	return nil
}

func (c *compiler) addVLANVNI(name string, s *api.SwitchVLANVNISpec) error {
	if reason := c.dropped[name]; reason != "" {
		// Left out of this generation by an earlier pass (see
		// compileSwitchConfig); run reports it.
		return excluded(compiledReasonNotRepresentable, "left out: %s", reason)
	}
	if c.vxlan == nil || string(c.vxlan.TunnelName) != string(s.Tunnel) {
		return excluded(compiledReasonDependencyMissing, "VXLAN tunnel %s is not a managed SwitchVXLANTunnel on this switch", s.Tunnel)
	}
	if len(s.ImportRouteTargets) > 8 || len(s.ExportRouteTargets) > 8 {
		return excluded(compiledReasonNotRepresentable, "an L2VNI has at most 8 import and 8 export route targets in schema version 1")
	}
	for _, other := range c.vniObjects {
		probe := &api.SwitchVLANVNI{Spec: *other}
		if vlanVNIOverlap(&api.SwitchVLANVNI{Spec: *s}, probe) {
			return excluded(compiledReasonConflict, "mapping overlaps VLAN, VNI, RD or route targets of VLAN %d", other.VLANID)
		}
	}
	v := c.vlan(s.VLANID)
	v.L2VNI = &api.SwitchConfigL2VNI{
		VNI: s.VNI, RouteDistinguisher: s.RouteDistinguisher,
		ImportRouteTargets: sortedStrings(s.ImportRouteTargets), ExportRouteTargets: sortedStrings(s.ExportRouteTargets),
	}
	c.vniObjects[name] = s
	return nil
}

func (c *compiler) addEVPN(s *api.SwitchEVPNSpec) error {
	if c.vxlan == nil || string(c.vxlan.TunnelName) != string(s.Tunnel) {
		return excluded(compiledReasonDependencyMissing, "VXLAN tunnel %s is not a managed SwitchVXLANTunnel on this switch", s.Tunnel)
	}
	if c.evpnCompiled {
		return excluded(compiledReasonConflict, "the switch already has an EVPN advertisement policy")
	}
	var mapped []*api.SwitchVLANVNISpec
	for _, ref := range s.MappingRefs {
		if c.dropped[ref.Name] != "" {
			continue // left out of the whole generation; its L2VNI is not configured
		}
		m := c.vniObjects[ref.Name]
		if m == nil {
			return excluded(compiledReasonDependencyMissing, "mapping %s is not a compiled SwitchVLANVNI on this switch", ref.Name)
		}
		mapped = append(mapped, m)
	}
	selected, err := c.selectedMappings(s.MappingSelector, s.MappingRefs)
	if err != nil {
		return err
	}
	for _, name := range selected {
		mapped = append(mapped, c.vniObjects[name])
	}
	c.selected = selected
	for _, m := range mapped {
		c.vlans[m.VLANID].L2VNI.Advertise = true
	}
	c.vxlan.EVPNAdminState = s.AdminState
	c.evpnCompiled = true
	return nil
}

func (c *compiler) addEVPNPeer(s *api.SwitchEVPNPeerSpec) error {
	if c.vxlan == nil {
		return excluded(compiledReasonDependencyMissing, "EVPN peers require a managed SwitchVXLANTunnel on this switch")
	}
	bgp := c.bgpPeers["default|"+string(s.Address)]
	if bgp == nil {
		return excluded(compiledReasonDependencyMissing, "EVPN requires a managed SwitchBGPPeer %s in the default VRF on this switch", s.Address)
	}
	if canonicalIP(string(bgp.LocalAddress)) != string(s.LocalAddress) || bgp.RemoteASN != s.RemoteASN {
		return excluded(compiledReasonConflict, "SwitchBGPPeer disagrees on the shared neighbor's ASN or localAddress")
	}
	imports, exports := s.ImportRouteTargets, s.ExportRouteTargets
	var skipped []string
	if s.Role != "Transit" {
		imports, exports = nil, nil
		for _, ref := range s.MappingRefs {
			if c.dropped[ref.Name] != "" {
				// Left out of the whole generation (see compileSwitchConfig):
				// its VNI is not configured, so no peer may permit its route
				// targets, explicit reference or not.
				skipped = append(skipped, ref.Name)
				continue
			}
			m := c.vniObjects[ref.Name]
			if m == nil {
				return excluded(compiledReasonDependencyMissing, "mapping %s is not a compiled SwitchVLANVNI on this switch", ref.Name)
			}
			imports = append(imports, m.ImportRouteTargets...)
			exports = append(exports, m.ExportRouteTargets...)
		}
	}
	imports, exports = sortedStrings(imports), sortedStrings(exports)
	if len(imports) > 16 || len(exports) > 16 {
		return excluded(compiledReasonNotRepresentable, "an EVPN peer has at most 16 import and 16 export route targets in schema version 1")
	}
	if s.Role != "Transit" {
		selected, err := c.selectedMappings(s.MappingSelector, s.MappingRefs)
		if err != nil {
			return err
		}
		// Selected mappings are added oldest first while they fit. One that
		// does not fit is left out of the whole generation (see run), never
		// the peer: a new tenant mapping must not take down the fabric's peer.
		for _, name := range selected {
			m := c.vniObjects[name]
			i, e := sortedStrings(append(slices.Clone(imports), m.ImportRouteTargets...)), sortedStrings(append(slices.Clone(exports), m.ExportRouteTargets...))
			i, e = slices.Compact(i), slices.Compact(e)
			if len(i) > 16 || len(e) > 16 {
				c.dropMapping(name, fmt.Sprintf("selected by SwitchEVPNPeer %s, which is at the schema version 1 limit of 16 import and 16 export route targets", s.Address))
				continue
			}
			imports, exports = i, e
			c.selected = append(c.selected, name)
		}
	}
	if s.Role != "Transit" && len(imports) == 0 && len(exports) == 0 {
		// A selector that leaves no compiled mapping is no route target
		// policy, and neither are mappingRefs whose mappings are all left out
		// of the generation: never activate a peer with an empty one.
		if len(skipped) > 0 {
			return excluded(compiledReasonDependencyMissing, "every mapping of the EVPN peer is left out of this generation (%s), so it has no route target", strings.Join(skipped, ", "))
		}
		if len(s.MappingRefs) == 0 {
			return excluded(compiledReasonDependencyMissing, "the EVPN peer has no mappingRefs and its mappingSelector selects no compiled Subnet mapping on this switch")
		}
	}
	c.evpnPeers[string(s.Address)] = &api.SwitchConfigEVPNPeer{
		Address: s.Address, LocalAddress: s.LocalAddress, Role: s.Role, AdminState: s.AdminState,
		ImportRouteTargets: imports, ExportRouteTargets: exports,
	}
	return nil
}

// selectsAnyMapping reports whether a mappingSelector selects at least one
// Manage SwitchVLANVNI of the switch that is a verified Subnet product. It
// runs before the mappings are compiled (BGP peers are compiled first), so
// that a selector that selects nothing never counts as an explicit EVPN
// policy for a shared neighbor.
func (c *compiler) selectsAnyMapping(selector *metav1.LabelSelector) bool {
	if selector == nil {
		return false
	}
	sel, err := mappingSelector(selector)
	if err != nil {
		return false
	}
	for _, src := range c.sources["VLANVNI"] {
		m, ok := src.Obj.(*api.SwitchVLANVNI)
		if ok && src.SubnetProduct && m.Spec.ManagementPolicy == api.NetworkManagementPolicyManage && sel.Matches(labels.Set(m.GetLabels())) {
			return true
		}
	}
	return false
}

// selectedMappings returns the compiled SwitchVLANVNIs of the switch that a
// mappingSelector selects, other than those in refs, oldest first. Only
// mappings that the SwitchConfig reconciler verified as the product of an
// existing Subnet can be selected: a label alone, which anyone who can
// create a SwitchVLANVNI can set, never adds a mapping to the platform's
// EVPN policy. Selected
// mappings that are not compiled, or not in Manage policy, are left out
// without error: a selector must not let one broken mapping exclude the
// EVPN object that every other mapping of the switch relies on.
func (c *compiler) selectedMappings(selector *metav1.LabelSelector, refs []api.NetworkSwitchReference) ([]string, error) {
	if selector == nil {
		return nil, nil
	}
	sel, err := mappingSelector(selector)
	if err != nil {
		return nil, err
	}
	explicit := map[string]bool{}
	for _, ref := range refs {
		explicit[ref.Name] = true
	}
	var names []string
	created := map[string]metav1.Time{}
	for _, src := range c.sources["VLANVNI"] {
		name := src.Obj.GetName()
		if !src.SubnetProduct || explicit[name] || c.vniObjects[name] == nil || c.dropped[name] != "" || !sel.Matches(labels.Set(src.Obj.GetLabels())) {
			continue
		}
		names = append(names, name)
		created[name] = src.Obj.GetCreationTimestamp()
	}
	// Oldest first: when a peer runs out of route targets, the mapping
	// created last is the one left out. Ordering by VLAN would let a new
	// Subnet that is handed a freed low VLAN ID displace a running one.
	sort.Slice(names, func(i, j int) bool {
		ta, tb := created[names[i]], created[names[j]]
		if !ta.Equal(&tb) {
			return ta.Before(&tb)
		}
		a, b := c.vniObjects[names[i]], c.vniObjects[names[j]]
		if a.VLANID != b.VLANID {
			return a.VLANID < b.VLANID
		}
		return names[i] < names[j]
	})
	return names, nil
}

// dropMapping removes a selected mapping that cannot be included from the
// generation. Its VLAN stays; its L2VNI is left out and the mapping is
// reported NotRepresentable by run.
func (c *compiler) dropMapping(name, reason string) {
	if c.dropped[name] == "" {
		c.dropped[name] = reason
	}
}

func (c *compiler) addDHCPRelay(s *api.SwitchDHCPRelaySpec) error {
	svi := c.l3["Vlan"+strconv.FormatUint(uint64(s.VLANID), 10)]
	if svi != nil && svi.VRF != s.VRF {
		return excluded(compiledReasonConflict, "relay VRF %s does not match the VLAN interface VRF %s", s.VRF, svi.VRF)
	}
	if svi == nil && s.VRF != "default" {
		return excluded(compiledReasonNotRepresentable, "a non-default relay VRF requires a managed SwitchL3Interface Vlan%d in that VRF", s.VLANID)
	}
	v := c.vlan(s.VLANID)
	v.DHCPRelay = &api.SwitchConfigDHCPRelay{IPv4Servers: sortedStrings(s.IPv4Servers), IPv6Servers: sortedStrings(s.IPv6Servers)}
	return nil
}

func sortedValues[K ~string | ~uint32, V any](m map[K]*V) []V {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]V, 0, len(keys))
	for _, k := range keys {
		out = append(out, *m[k])
	}
	return out
}

//nolint:gocyclo // Assembles every section of the spec in a fixed order.
func (c *compiler) assemble(schemaVersion int32) api.SwitchConfigSpec {
	spec := api.SwitchConfigSpec{SchemaVersion: schemaVersion}
	shared := map[string]map[string][]string{}
	addShared := func(table, key string, fields ...string) {
		if shared[table] == nil {
			shared[table] = map[string][]string{}
		}
		shared[table][key] = append(shared[table][key], fields...)
	}
	if c.frrMode != "" {
		c.ensureSystem().FRRMode = c.frrMode
		addShared("DEVICE_METADATA", "localhost", "docker_routing_config_mode")
	}
	spec.System = c.system
	spec.Management = c.management

	ports := make([]string, 0, len(c.breakouts))
	for name := range c.breakouts {
		ports = append(ports, name)
	}
	slices.Sort(ports)
	for _, name := range ports {
		spec.Breakouts = append(spec.Breakouts, c.breakouts[name])
	}

	for name, mem := range c.membership {
		m := &api.SwitchConfigVLANMembership{Untagged: mem.untagged, Tagged: vlanRanges(mem.tagged)}
		if pc := c.portChannels[name]; pc != nil {
			pc.VLANs = m
			continue
		}
		c.port(name).VLANs = m
	}
	for name, p := range c.ports {
		if p.Buffers != nil {
			slices.SortFunc(p.Buffers.PriorityGroups, func(a, b api.SwitchConfigPriorityGroupBuffer) int { return strings.Compare(a.Range, b.Range) })
			slices.SortFunc(p.Buffers.Queues, func(a, b api.SwitchConfigQueueBuffer) int { return strings.Compare(a.Range, b.Range) })
		}
		// A PORT key is owned only in the fields a SwitchInterface manages.
		// Ports present only for VLAN, QoS or buffer bindings observe PORT.
		if fields := c.portFields[name]; len(fields) > 0 {
			list := make([]string, 0, len(fields))
			for f := range fields {
				list = append(list, f)
			}
			addShared("PORT", name, list...)
		} else {
			c.observe("PORT", name)
		}
	}
	spec.Ports = sortedValues(c.ports)
	spec.PortChannels = sortedValues(c.portChannels)
	spec.VLANs = sortedValues(c.vlans)
	vrfs := make([]string, 0, len(c.vrfs))
	for name := range c.vrfs {
		vrfs = append(vrfs, name)
	}
	slices.Sort(vrfs)
	for _, name := range vrfs {
		spec.VRFs = append(spec.VRFs, api.SwitchConfigVRF{Name: name})
	}
	spec.L3Interfaces = sortedValues(c.l3)
	spec.StaticRoutes = sortedValues(c.routes)
	spec.BGP = sortedValues(c.bgp)
	spec.BGPPeers = sortedValues(c.bgpPeers)
	spec.VXLAN = c.vxlan
	spec.EVPNPeers = sortedValues(c.evpnPeers)
	spec.MLAG = c.mlag
	spec.ACLTables = sortedValues(c.acls)
	if len(c.qosMaps) > 0 || len(c.schedulers) > 0 {
		spec.QoS = &api.SwitchConfigQoS{Maps: sortedValues(c.qosMaps), Schedulers: sortedValues(c.schedulers)}
	}
	if len(c.pools) > 0 || len(c.profiles) > 0 {
		spec.Buffers = &api.SwitchConfigBuffers{Pools: sortedValues(c.pools), Profiles: sortedValues(c.profiles)}
	}

	ownership := &api.SwitchConfigOwnership{}
	tables := map[string]bool{}
	for t := range c.observed {
		tables[t] = true
	}
	for t := range c.observedAll {
		tables[t] = true
	}
	for _, t := range sortedKeys(tables) {
		entry := api.SwitchConfigObservedTable{Table: api.OwnershipTable(t)}
		if !c.observedAll[t] {
			for _, k := range sortedKeys(c.observed[t]) {
				entry.Keys = append(entry.Keys, api.OwnershipKey(k))
			}
		}
		ownership.Observed = append(ownership.Observed, entry)
	}
	for _, t := range sortedKeys(shared) {
		for _, k := range sortedKeys(shared[t]) {
			ownership.Shared = append(ownership.Shared, api.SwitchConfigSharedKey{Table: api.OwnershipTable(t), Key: api.OwnershipKey(k), Fields: sortedStrings(shared[t][k])})
		}
	}
	if len(ownership.Observed) > 0 || len(ownership.Shared) > 0 {
		spec.Ownership = ownership
	}
	return spec
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// checkSwitchConfigLimits reports a spec that the SwitchConfig schema would
// reject as a whole. The compiler then keeps the previous SwitchConfig.
func checkSwitchConfigLimits(spec *api.SwitchConfigSpec) error {
	for _, l := range []struct {
		name     string
		got, max int
	}{
		{"breakouts", len(spec.Breakouts), 256}, {"ports", len(spec.Ports), 512}, {"portChannels", len(spec.PortChannels), 512},
		{"vlans", len(spec.VLANs), 4094}, {"vrfs", len(spec.VRFs), 512}, {"l3Interfaces", len(spec.L3Interfaces), 2048},
		{"staticRoutes", len(spec.StaticRoutes), 2048}, {"bgp", len(spec.BGP), 256}, {"bgpPeers", len(spec.BGPPeers), 512},
		{"evpnPeers", len(spec.EVPNPeers), 256}, {"aclTables", len(spec.ACLTables), 64},
	} {
		if l.got > l.max {
			return fmt.Errorf("%s has %d entries; schema version 1 allows %d", l.name, l.got, l.max)
		}
	}
	for _, p := range spec.Ports {
		if p.VLANs != nil && len(p.VLANs.Tagged) > 256 {
			return fmt.Errorf("port %s has %d tagged VLAN ranges; schema version 1 allows 256", p.Name, len(p.VLANs.Tagged))
		}
	}
	for _, p := range spec.PortChannels {
		if p.VLANs != nil && len(p.VLANs.Tagged) > 256 {
			return fmt.Errorf("port channel %s has %d tagged VLAN ranges; schema version 1 allows 256", p.Name, len(p.VLANs.Tagged))
		}
	}
	if q := spec.QoS; q != nil && (len(q.Maps) > 64 || len(q.Schedulers) > 64) {
		return fmt.Errorf("qos has more maps or schedulers than schema version 1 allows (64)")
	}
	if b := spec.Buffers; b != nil && (len(b.Pools) > 16 || len(b.Profiles) > 64) {
		return fmt.Errorf("buffers have more pools (16) or profiles (64) than schema version 1 allows")
	}
	if o := spec.Ownership; o != nil {
		if len(o.Observed) > 128 || len(o.Shared) > 4096 {
			return fmt.Errorf("ownership has more entries than schema version 1 allows")
		}
		for _, t := range o.Observed {
			if len(t.Keys) > 4096 {
				return fmt.Errorf("ownership of table %s has more keys than schema version 1 allows", t.Table)
			}
		}
	}
	return nil
}
