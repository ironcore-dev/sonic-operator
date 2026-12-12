// SPDX-License-Identifier: Apache-2.0

package switchcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// DiffState is the state of one entry of a Diff.
type DiffState string

const (
	// DiffInSync: the running configuration matches the entry.
	DiffInSync DiffState = "InSync"
	// DiffDrifted: the entry exists on the switch and differs.
	DiffDrifted DiffState = "Drifted"
	// DiffMissing: the entry does not exist on the switch.
	DiffMissing DiffState = "Missing"
	// DiffError: the switch could not read the entry.
	DiffError DiffState = "Error"
)

// DiffReport is the output of the Diff command: the switch's SwitchConfig as
// the switchlet translates it, compared entry by entry with the running
// configuration. It is compact JSON that always fits the switch's output
// limit: entries in sync are only counted, and when the entries that differ
// do not fit either, the report is cut at an entry boundary and says so.
type DiffReport struct {
	SwitchConfig      string `json:"switchConfig"`
	Generation        int64  `json:"generation"`
	AppliedGeneration int64  `json:"appliedGeneration"`
	// NotTranslated is set when the switchlet cannot translate the
	// SwitchConfig; Entries is empty then.
	NotTranslated string `json:"notTranslated,omitempty"`
	// InSyncEntries counts the entries in sync; they are not listed.
	InSyncEntries int `json:"inSyncEntries,omitempty"`
	// Entries are the entries that differ or could not be read.
	Entries []DiffEntry `json:"entries,omitempty"`
	// ExtraClaims are configuration the switch owns that the desired
	// generation does not contain.
	ExtraClaims []string `json:"extraClaims,omitempty"`
	// Truncated is set when the report was cut at the output limit:
	// OmittedEntries entries that differ and OmittedExtraClaims extra
	// claims are not listed.
	Truncated          bool `json:"truncated,omitempty"`
	OmittedEntries     int  `json:"omittedEntries,omitempty"`
	OmittedExtraClaims int  `json:"omittedExtraClaims,omitempty"`
}

// ErrDiffTooLarge is returned by Fit when not even the report's counts fit
// the limit.
var ErrDiffTooLarge = errors.New("the output limit is too small for a diff report")

// Fit encodes the report as compact JSON of at most limit bytes, followed by
// a newline. Entries in sync are counted instead of listed. When the rest
// does not fit, the listed entries and then the extra claims are cut at an
// element boundary and the report is marked Truncated with what it left
// out; the result is always a whole JSON document.
func (r *DiffReport) Fit(limit int) ([]byte, error) {
	differ := make([]DiffEntry, 0, len(r.Entries))
	for _, e := range r.Entries {
		if e.State == DiffInSync {
			r.InSyncEntries++
			continue
		}
		differ = append(differ, e)
	}
	entries, claims := differ, r.ExtraClaims
	encode := func(ne, nc int) ([]byte, error) {
		c := *r
		c.Entries, c.ExtraClaims = entries[:ne], claims[:nc]
		c.OmittedEntries, c.OmittedExtraClaims = len(entries)-ne, len(claims)-nc
		c.Truncated = c.OmittedEntries > 0 || c.OmittedExtraClaims > 0
		b, err := json.Marshal(&c)
		if err != nil {
			return nil, err
		}
		return append(b, '\n'), nil
	}
	b, err := encode(len(entries), len(claims))
	if err != nil || len(b) <= limit {
		r.Entries = entries
		return b, err
	}
	// The largest prefix that fits, entries first: the size grows with
	// every element kept.
	fits := func(ne, nc int) bool {
		b, err := encode(ne, nc)
		return err == nil && len(b) <= limit
	}
	ne := sort.Search(len(entries)+1, func(n int) bool { return !fits(n, 0) }) - 1
	nc := 0
	if ne == len(entries) {
		nc = sort.Search(len(claims)+1, func(n int) bool { return !fits(ne, n) }) - 1
	}
	if ne < 0 || nc < 0 {
		return nil, fmt.Errorf("%w (%d bytes)", ErrDiffTooLarge, limit)
	}
	b, err = encode(ne, nc)
	if err != nil {
		return nil, err
	}
	r.Entries, r.ExtraClaims = entries[:ne], claims[:nc]
	r.OmittedEntries, r.OmittedExtraClaims = len(entries)-ne, len(claims)-nc
	r.Truncated = true
	return b, nil
}

// DiffEntry compares one entry.
type DiffEntry struct {
	Source   string          `json:"source"`
	Kind     string          `json:"kind"`
	OwnerID  string          `json:"ownerID"`
	State    DiffState       `json:"state"`
	Message  string          `json:"message,omitempty"`
	Desired  json.RawMessage `json:"desired,omitempty"`
	Observed json.RawMessage `json:"observed,omitempty"`
}

// InSync reports whether every entry is in sync and nothing extra is owned.
func (r *DiffReport) InSync() bool {
	if r.NotTranslated != "" || len(r.ExtraClaims) > 0 || r.Truncated || r.OmittedEntries > 0 || r.OmittedExtraClaims > 0 {
		return false
	}
	for _, e := range r.Entries {
		if e.State != DiffInSync {
			return false
		}
	}
	return true
}

// Redacted is what Redact puts in place of a secret value.
const Redacted = "<redacted>"

// secretKey reports whether a JSON key may hold a secret. Command output is
// readable by everyone who may read the SwitchCommand, so secret values
// never go into it, also not in a diff.
func secretKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range []string{"password", "passwd", "secret", "community", "token", "authkey", "privkey", "sharedkey", "tacacskey", "radiuskey"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return k == "key" || strings.HasSuffix(k, "_key")
}

// Redact replaces the values of keys that may hold secrets. A document that
// is not JSON is dropped.
func Redact(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return json.RawMessage(fmt.Sprintf("%q", "<not JSON, not shown>"))
	}
	out, err := json.Marshal(redact(v))
	if err != nil {
		return nil
	}
	return out
}

func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if secretKey(k) {
				out[k] = Redacted
				continue
			}
			out[k] = redact(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redact(val)
		}
		return out
	}
	return v
}

// Flatten turns a JSON document into path/value pairs, for a line diff.
func Flatten(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		out[""] = string(raw)
		return out
	}
	flatten("", v, out)
	return out
}

func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			out[prefix] = "{}"
		}
		for _, k := range slices.Sorted(maps.Keys(t)) {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, t[k], out)
		}
	case []any:
		if len(t) == 0 {
			out[prefix] = "[]"
		}
		for i, val := range t {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), val, out)
		}
	default:
		b, _ := json.Marshal(t)
		out[prefix] = string(b)
	}
}
