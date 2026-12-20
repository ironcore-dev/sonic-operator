// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MaxSwitchConfigEntries bounds one SwitchConfig delivery. It is far above
// what a switch carries and only stops a malformed request early.
const MaxSwitchConfigEntries = 4096

// switchConfigDeliveredKinds are the kinds the manager writes through
// SwitchConfig delivery when it is enabled. FRRMigration, the only other
// network kind, stays on its per-kind write path, whose controller also
// drives recovery of its journaled operations. Management and System are
// host kinds (HostKind): only the transaction engine applies them.
var switchConfigDeliveredKinds = map[string]bool{
	"PortChannel": true, "VRF": true, "L3Interface": true, "StaticRoute": true, "BGP": true, "BGPPeer": true, "DHCPRelay": true,
	"ACLPolicy": true, "ACLBinding": true, "QoSMap": true, "Scheduler": true, "QoSBinding": true,
	"BufferPool": true, "BufferProfile": true, "BufferPG": true, "BufferQueue": true,
	"VXLANTunnel": true, "VLANVNI": true, "VLAN": true,
	"Port": true, "EVPN": true, "EVPNPeer": true, "MLAG": true,
	"Management": true, "System": true,
}

// HostKind reports whether kind is a host kind: SwitchManagement or
// SwitchSystem. Their entries carry the host request (the JSON of the host
// protocol's request, credentials included) as spec, and the agent applies
// them only inside its transaction engine.
func HostKind(kind string) bool { return kind == "Management" || kind == "System" }

// SwitchConfigDeliveredKind reports whether kind is written through
// SwitchConfig delivery.
func SwitchConfigDeliveredKind(kind string) bool { return switchConfigDeliveredKinds[kind] }

// SwitchConfigDelivery is one SwitchConfig generation sent to the agent. Each
// entry is a request the per-kind Ensure RPC accepts, so the agent dispatches
// it to the same backend, gates and journal as that RPC.
type SwitchConfigDelivery struct {
	SwitchConfigUID string
	Generation      int64
	Entries         []SwitchConfigEntry
	// Ownership carries the generation's claims; nil sends none, and the
	// agent then neither deletes nor checks observed keys.
	Ownership *SwitchConfigOwnership
	// RequireTransaction makes the agent refuse the delivery unless it
	// applies it through its transaction engine.
	RequireTransaction bool
	// ConfirmOnly makes the agent only confirm the transaction of this
	// generation in flight whose entries the delivery carries unchanged; it
	// starts no transaction and writes nothing else, and answers
	// NOT_IN_FLIGHT when there is no such transaction. Only an agent that
	// reported SwitchConfigReport.ConfirmOnlySupported honours it.
	ConfirmOnly bool
}

// SwitchConfigOwnership is the ownership section of a delivery.
type SwitchConfigOwnership struct {
	// Claims are ClaimID(kind, ownerID) of every object the generation
	// owns, whether or not its entry is sent. A claim of the last applied
	// generation that is missing is deleted on the switch.
	// KindClaim(kind) keeps every claim of the kind: the controller may not
	// write the kind and therefore asks for none of its deletes.
	Claims []string
	// Observed tables and keys; an empty key list means the whole table.
	Observed []SwitchConfigObservedTable
	// Shared keys are owned only in the listed fields.
	Shared []SwitchConfigSharedKey
	// ConfirmedGeneration is the generation whose claims an operator
	// confirmed after the switch reported OwnershipUnknown; 0 for none.
	ConfirmedGeneration int64
}

// SwitchConfigObservedTable marks a table, or some of its keys, observed.
type SwitchConfigObservedTable struct {
	Table string
	Keys  []string
}

// SwitchConfigSharedKey lists the owned fields of a shared key.
type SwitchConfigSharedKey struct {
	Table  string
	Key    string
	Fields []string
}

// Ownership states reported by the agent.
const (
	// OwnershipKnown: the switch holds the claims of the last applied
	// generation and deletes claims that a new generation drops.
	OwnershipKnown = "Known"
	// OwnershipUnknown: the switch lost its record of the claims. It deletes
	// nothing until an operator confirms the claims of a generation.
	OwnershipUnknown = "OwnershipUnknown"
)

// Reasons of a refused entry.
const (
	// EntryReasonObserved: the entry writes a key that is observed.
	EntryReasonObserved = "Observed"
	// EntryReasonSharedField: the entry writes a field of a shared key that
	// is not owned.
	EntryReasonSharedField = "SharedField"
	// EntryReasonForeignConflict: the entry conflicts with foreign
	// configuration, which is left untouched.
	EntryReasonForeignConflict = "ForeignConflict"
)

// SwitchConfigReport is the generation-level part of the agent's answer.
type SwitchConfigReport struct {
	// Ownership is OwnershipKnown, OwnershipUnknown, or empty when the
	// delivery carried no ownership.
	Ownership string
	// Deleted lists the claims whose owned configuration was deleted.
	Deleted []string
	// DeleteBlocked lists claims that were not deleted, each with its reason.
	DeleteBlocked []string
	// Transactional is set when the agent applied the delivery through its
	// transaction engine.
	Transactional bool
	// ConfirmOnlySupported is set by an agent that honours
	// SwitchConfigDelivery.ConfirmOnly.
	ConfirmOnlySupported bool
}

// GetDeleted returns Deleted; nil-safe.
func (r *SwitchConfigReport) GetDeleted() []string {
	if r == nil {
		return nil
	}
	return r.Deleted
}

// GetDeleteBlocked returns DeleteBlocked; nil-safe.
func (r *SwitchConfigReport) GetDeleteBlocked() []string {
	if r == nil {
		return nil
	}
	return r.DeleteBlocked
}

// ClaimID is the claim of one object: "<kind>/<ownerID>".
func ClaimID(kind, ownerID string) string { return kind + "/" + ownerID }

// KindClaim claims every object of a kind: "<kind>/*".
func KindClaim(kind string) string { return kind + "/*" }

// MaxSwitchConfigClaims bounds the claims of one delivery.
const MaxSwitchConfigClaims = 4 * MaxSwitchConfigEntries

// SwitchConfigEntry is one entry of a delivery. Source names the object it
// was taken from, as "<kind>/<name>".
type SwitchConfigEntry struct {
	Source  string
	Network *NetworkRequest
}

// SwitchConfigEntryResult is the agent's result for one entry. Attempted is
// false when the request was cancelled before the entry was dispatched.
type SwitchConfigEntryResult struct {
	Source    string
	Attempted bool
	Status    *Status
	Network   *NetworkResult
	// Reason classifies a refused entry (EntryReason*).
	Reason string
}

// Failed reports whether the entry was not applied without error.
func (r *SwitchConfigEntryResult) Failed() bool {
	return r == nil || !r.Attempted || (r.Status != nil && r.Status.Code != 0) || r.Network == nil
}

// ValidateSwitchConfigDelivery validates the envelope and every entry with
// the same checks as a single network write. Sources and kind/owner pairs
// must be unique, so one generation never writes the same object twice.
func ValidateSwitchConfigDelivery(d *SwitchConfigDelivery) error {
	if d == nil {
		return fmt.Errorf("switch config delivery required")
	}
	if d.SwitchConfigUID == "" || len(d.SwitchConfigUID) > 256 {
		return fmt.Errorf("switch config UID required (maximum 256 bytes)")
	}
	if d.Generation <= 0 {
		return fmt.Errorf("switch config generation must be positive")
	}
	if len(d.Entries) > MaxSwitchConfigEntries {
		return fmt.Errorf("switch config delivery has more than %d entries", MaxSwitchConfigEntries)
	}
	sources := map[string]bool{}
	owners := map[string]bool{}
	for i, e := range d.Entries {
		if e.Source == "" || len(e.Source) > 512 {
			return fmt.Errorf("entry %d: source required (maximum 512 bytes)", i)
		}
		if sources[e.Source] {
			return fmt.Errorf("entry %d: duplicate source %q", i, e.Source)
		}
		sources[e.Source] = true
		if e.Network == nil {
			return fmt.Errorf("entry %d (%s): network request required", i, e.Source)
		}
		if err := validateEntryRequest(e.Network); err != nil {
			return fmt.Errorf("entry %d (%s): %w", i, e.Source, err)
		}
		owner := e.Network.Kind + "/" + e.Network.OwnerID
		if owners[owner] {
			return fmt.Errorf("entry %d (%s): duplicate kind and owner", i, e.Source)
		}
		owners[owner] = true
	}
	return validateSwitchConfigOwnership(d)
}

// validateEntryRequest checks the request of one entry: a network request,
// or for a host kind an owner and a JSON object, which the agent decodes and
// validates with the host protocol's rules.
func validateEntryRequest(r *NetworkRequest) error {
	if !HostKind(r.Kind) {
		return ValidateNetworkRequest(r, true)
	}
	if r.OwnerID == "" || len(r.OwnerID) > 256 {
		return fmt.Errorf("owner UID required for writes (maximum 256 bytes)")
	}
	if len(r.Spec) == 0 || len(r.Spec) > 1<<20 || !json.Valid(r.Spec) || r.Spec[0] != '{' {
		return fmt.Errorf("valid host request JSON object required (maximum 1 MiB)")
	}
	return nil
}

// validateSwitchConfigOwnership checks the ownership section: well-formed
// unique claims that include every entry, so an entry is never written
// while its claim is dropped, and bounded observed and shared lists.
func validateSwitchConfigOwnership(d *SwitchConfigDelivery) error {
	o := d.Ownership
	if o == nil {
		return nil
	}
	if len(o.Claims) > MaxSwitchConfigClaims || len(o.Observed) > 128 || len(o.Shared) > MaxSwitchConfigEntries {
		return fmt.Errorf("switch config ownership is too large")
	}
	if o.ConfirmedGeneration < 0 {
		return fmt.Errorf("confirmed generation must not be negative")
	}
	claims := map[string]bool{}
	for _, c := range o.Claims {
		kind, owner, ok := strings.Cut(c, "/")
		if !ok || kind == "" || owner == "" || len(c) > 512 || strings.ContainsAny(c, " \t\n") {
			return fmt.Errorf("invalid claim %q", c)
		}
		if claims[c] {
			return fmt.Errorf("duplicate claim %q", c)
		}
		claims[c] = true
	}
	for i, e := range d.Entries {
		if !claims[ClaimID(e.Network.Kind, e.Network.OwnerID)] {
			return fmt.Errorf("entry %d (%s): not among the claims", i, e.Source)
		}
	}
	for _, t := range o.Observed {
		if !validOwnershipName(t.Table, 64) || len(t.Keys) > MaxSwitchConfigEntries {
			return fmt.Errorf("invalid observed table %q", t.Table)
		}
		for _, k := range t.Keys {
			if !validOwnershipName(k, 256) {
				return fmt.Errorf("invalid observed key %q", k)
			}
		}
	}
	for _, sk := range o.Shared {
		if !validOwnershipName(sk.Table, 64) || !validOwnershipName(sk.Key, 256) || len(sk.Fields) == 0 || len(sk.Fields) > 64 {
			return fmt.Errorf("invalid shared key %q|%q", sk.Table, sk.Key)
		}
		for _, f := range sk.Fields {
			if !validOwnershipName(f, 64) {
				return fmt.Errorf("invalid shared field %q", f)
			}
		}
	}
	return nil
}

func validOwnershipName(s string, limit int) bool {
	return s != "" && len(s) <= limit && !strings.ContainsAny(s, " \t\n")
}
