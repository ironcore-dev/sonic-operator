// SPDX-License-Identifier: Apache-2.0

package txntest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// memory is the smallest switch the suite accepts: two owned keys and one of
// another writer.
type memory struct {
	running, saved map[string]string
	budget         int // operations until failure; negative: no limit
	failed         bool
}

func (m *memory) op() error {
	if m.budget == 0 {
		m.failed = true
		return errors.New("backend unavailable")
	}
	m.budget--
	return nil
}

type memoryGroup struct{ m *memory }

type memorySnapshot struct{ Running, Saved map[string]string }

var owned = []string{"a", "b"}

func (g memoryGroup) Name() string            { return "memory" }
func (g memoryGroup) Deadline() time.Duration { return 0 }
func (g memoryGroup) Snapshot(context.Context) ([]byte, error) {
	return json.Marshal(memorySnapshot{g.m.running, g.m.saved})
}
func (g memoryGroup) Persist(context.Context) error {
	if err := g.m.op(); err != nil {
		return err
	}
	g.m.saved = maps.Clone(g.m.running)
	return nil
}
func (g memoryGroup) Restore(_ context.Context, data []byte) error {
	var s memorySnapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	for _, db := range []struct{ to, from map[string]string }{{g.m.running, s.Running}, {g.m.saved, s.Saved}} {
		for _, k := range owned {
			if err := g.m.op(); err != nil {
				return err
			}
			if v, ok := db.from[k]; ok {
				db.to[k] = v
			} else {
				delete(db.to, k)
			}
		}
	}
	return nil
}

func TestSuite(t *testing.T) {
	TestGroup(t, func(*testing.T) *Switch {
		m := &memory{running: map[string]string{"a": "1", "other": "1"}, budget: -1}
		m.saved = maps.Clone(m.running)
		set := func(k, v string) func(context.Context) error {
			return func(context.Context) error { m.running[k] = v; return nil }
		}
		text := func(db map[string]string) string {
			b, err := json.Marshal(db)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		return &Switch{
			Open:    func(*testing.T) txn.Group { return memoryGroup{m} },
			Steps:   []func(context.Context) error{set("a", "2"), set("b", "2")},
			Running: func(*testing.T) string { return text(m.running) },
			Saved:   func(*testing.T) string { return text(m.saved) },
			Foreign: func(*testing.T) { m.running["other"] = "2" },
			Reboot:  func(*testing.T) { m.running = maps.Clone(m.saved) },
			FailAfter: func(_ *testing.T, n int) func() bool {
				m.budget, m.failed = n, false
				return func() bool { m.budget = -1; return m.failed }
			},
		}
	})
}
