// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

var switchConfigOwnershipFile = flag.String("switchconfig-ownership-file", "", "Private absolute path of the local ownership record: the claims of the last applied SwitchConfig generation. With it, a claim that a new generation drops is deleted on the switch, and a lost record is reported as OwnershipUnknown until an operator confirms the claims; nothing is deleted meanwhile. Requires --switchconfig-transactions. Unset: the agent never deletes")

// networkOwnershipBackend is what the ownership rules need from the backend.
type networkOwnershipBackend interface {
	// NetworkClaims returns the claims of every record in the network journal.
	NetworkClaims(context.Context) (map[string]bool, error)
	// NetworkPlannedKeys returns the keys and fields a request would write.
	NetworkPlannedKeys(context.Context, *agent.NetworkRequest) (map[string][]string, error)
	// DeleteNetworkClaim deletes the owned configuration of one claim.
	DeleteNetworkClaim(ctx context.Context, kind, ownerID string) error
}

// ownershipRecord is the local record of the claims of the last applied
// generation.
type ownershipRecord struct {
	Version         int      `json:"version"`
	SwitchConfigUID string   `json:"switchConfigUID"`
	Generation      int64    `json:"generation"`
	Claims          []string `json:"claims"`
}

const ownershipRecordVersion = 1

// ownershipStore keeps the ownership record in one file.
type ownershipStore struct{ path string }

func newOwnershipStore(path string) (*ownershipStore, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("--switchconfig-ownership-file requires an absolute path")
	}
	path = filepath.Clean(path)
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("the directory of --switchconfig-ownership-file must exist")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("the directory of --switchconfig-ownership-file must not be writable by group or others")
	}
	return &ownershipStore{path: path}, nil
}

// load returns the record, nil when there is none, or an error when it
// cannot be trusted.
func (s *ownershipStore) load() (*ownershipRecord, error) {
	f, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("ownership record must be a private regular file")
	}
	var r ownershipRecord
	d := json.NewDecoder(io.LimitReader(f, 8<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return nil, fmt.Errorf("invalid ownership record: %w", err)
	}
	if r.Version != ownershipRecordVersion || r.Generation < 0 || r.Claims == nil {
		return nil, fmt.Errorf("invalid ownership record")
	}
	return &r, nil
}

// save replaces the record atomically and durably.
func (s *ownershipStore) save(r *ownershipRecord) error {
	if r.Claims == nil {
		// An empty record is an empty list; null is refused on load.
		r.Claims = []string{}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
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
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// configureOwnership opens the local ownership record. A switch without a
// record that holds no network records starts with an empty one: it has
// nothing it could have lost. On any other switch a missing record means
// the claims are unknown.
func configureOwnership(ctx context.Context, server *proxyServer, path string, transactions bool) error {
	if path == "" {
		return nil
	}
	if !transactions {
		return fmt.Errorf("--switchconfig-ownership-file requires --switchconfig-transactions: deletes are applied only inside a transaction")
	}
	backend, ok := server.SwitchAgent.(networkOwnershipBackend)
	if !ok {
		return fmt.Errorf("backend does not support ownership")
	}
	store, err := newOwnershipStore(path)
	if err != nil {
		return err
	}
	record, err := store.load()
	if err == nil && record == nil {
		claims, err := backend.NetworkClaims(ctx)
		if err != nil {
			return err
		}
		if len(claims) == 0 {
			if err := store.save(&ownershipRecord{Version: ownershipRecordVersion, Claims: []string{}}); err != nil {
				return err
			}
		} else {
			log.Printf("no ownership record, but the network journal holds %d claims: ownership is unknown until an operator confirms the claims of a generation", len(claims))
		}
	}
	server.ownership = store
	return nil
}

// ownershipRound is the ownership state of one ApplySwitchConfig call.
type ownershipRound struct {
	// known: the record of the last applied generation is present.
	known bool
	// confirmed: unknown, and an operator confirmed this generation.
	confirmed bool
	previous  []string
	// removed are the claims to delete, in delete order.
	removed []string
	// deleted and blocked are filled when the call applies the generation.
	deleted, blocked []string
}

func (r *ownershipRound) state() string {
	if r.known || r.confirmed {
		return agent.OwnershipKnown
	}
	return agent.OwnershipUnknown
}

// prepareOwnership loads the record and computes the claims to delete. It
// returns nil when the request carries no ownership or the agent keeps no
// record. A missing or unusable record means ownership is unknown.
func (s *proxyServer) prepareOwnership(request *pb.ApplySwitchConfigRequest) *ownershipRound {
	o := request.GetOwnership()
	if o == nil || s.ownership == nil {
		return nil
	}
	round := &ownershipRound{}
	record, err := s.ownership.load()
	if err != nil {
		log.Printf("ownership record unusable, ownership is unknown: %v", err)
	}
	if record != nil {
		round.known = true
		round.previous = record.Claims
	}
	if !round.known {
		round.confirmed = o.GetConfirmedGeneration() == request.GetGeneration()
		return round
	}
	keep := map[string]bool{}
	for _, c := range o.GetClaims() {
		keep[c] = true
	}
	for _, c := range round.previous {
		kind, _, _ := strings.Cut(c, "/")
		if !keep[c] && !keep[agent.KindClaim(kind)] {
			round.removed = append(round.removed, c)
		}
	}
	sort.SliceStable(round.removed, func(i, j int) bool {
		ki, _, _ := strings.Cut(round.removed[i], "/")
		kj, _, _ := strings.Cut(round.removed[j], "/")
		if ri, rj := sonic.NetworkDeleteRank(ki), sonic.NetworkDeleteRank(kj); ri != rj {
			return ri < rj
		}
		return round.removed[i] < round.removed[j]
	})
	return round
}

// deleteClaims deletes the removed claims within the transaction. A claim
// outside the local write ceiling or refused by the backend's safety checks
// is blocked: nothing is written for it and it stays claimed. Any other
// error fails the generation, which is then rolled back.
func (s *proxyServer) deleteClaims(ctx context.Context, round *ownershipRound) error {
	backend := s.SwitchAgent.(networkOwnershipBackend)
	for _, claim := range round.removed {
		kind, owner, _ := strings.Cut(claim, "/")
		if agent.HostKind(kind) {
			// Management and System configuration stays when its object
			// goes, as on the host write path: the claim is only dropped
			// from the record.
			continue
		}
		if !s.writes.AllowsNetworkKind(kind) {
			round.blocked = append(round.blocked, fmt.Sprintf("%s: outside the local write ceiling (%s)", claim, s.writes))
			continue
		}
		err := backend.DeleteNetworkClaim(ctx, kind, owner)
		switch {
		case err == nil:
			round.deleted = append(round.deleted, claim)
		case sonic.IsDeleteBlocked(err):
			round.blocked = append(round.blocked, fmt.Sprintf("%s: %v", claim, err))
		default:
			return fmt.Errorf("delete %s: %w", claim, err)
		}
	}
	return nil
}

// recordOwnership saves the claims of an applied generation: its own claims
// and those of the previous record whose configuration is still on the
// switch because their delete was blocked.
func (s *proxyServer) recordOwnership(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) error {
	claims := map[string]bool{}
	for _, c := range request.GetOwnership().GetClaims() {
		if _, owner, _ := strings.Cut(c, "/"); owner != "*" {
			claims[c] = true
		}
	}
	if round.known {
		present, err := s.SwitchAgent.(networkOwnershipBackend).NetworkClaims(ctx)
		if err != nil {
			return err
		}
		for _, c := range round.previous {
			if present[c] {
				claims[c] = true
			}
		}
	}
	return s.ownership.save(&ownershipRecord{Version: ownershipRecordVersion, SwitchConfigUID: request.GetSwitchConfigUid(), Generation: request.GetGeneration(), Claims: slices.Sorted(maps.Keys(claims))})
}

// ownershipRefusal checks one entry against the observed and shared keys of
// the request. It returns a reason and message when the entry must not be
// written.
func (s *proxyServer) ownershipRefusal(ctx context.Context, o *pb.SwitchConfigOwnership, network *pb.NetworkRequest) (string, string) {
	if len(o.GetObserved()) == 0 && len(o.GetShared()) == 0 || agent.HostKind(network.GetKind()) {
		// A host entry writes only its own host tables, which its claim
		// holds alone; the compiler observes them only for an Observe
		// object, which has no entry.
		return "", ""
	}
	backend, ok := s.SwitchAgent.(networkOwnershipBackend)
	if !ok {
		return agent.EntryReasonObserved, "the agent cannot check observed keys"
	}
	planned, err := backend.NetworkPlannedKeys(ctx, &agent.NetworkRequest{Kind: network.GetKind(), OwnerID: network.GetOwnerId(), Spec: network.GetSpecJson()})
	if err != nil {
		// The write path plans the same way and reports this itself.
		return "", ""
	}
	for _, key := range slices.Sorted(maps.Keys(planned)) {
		table, name, _ := strings.Cut(key, "|")
		for _, t := range o.GetObserved() {
			if t.GetTable() == table && (len(t.GetKeys()) == 0 || slices.Contains(t.GetKeys(), name)) {
				return agent.EntryReasonObserved, fmt.Sprintf("writes %s, which is observed and never changed", key)
			}
		}
		for _, shared := range o.GetShared() {
			if shared.GetTable() != table || shared.GetKey() != name {
				continue
			}
			for _, field := range planned[key] {
				if !slices.Contains(shared.GetFields(), field) {
					return agent.EntryReasonSharedField, fmt.Sprintf("writes field %s of %s, which is shared and not owned", field, key)
				}
			}
		}
	}
	return "", ""
}

// entryReason classifies a backend refusal.
func entryReason(st *pb.Status) string {
	if st.GetCode() == agenterrors.ALREADY_EXISTS && strings.HasPrefix(st.GetMessage(), sonic.ConflictingFieldMessage) {
		return agent.EntryReasonForeignConflict
	}
	return ""
}
