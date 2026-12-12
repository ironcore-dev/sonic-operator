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
	"unicode"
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
// a newline, and returns the report it encoded. Entries in sync are counted
// instead of listed. When the rest does not fit, the listed entries and then
// the extra claims are cut at an element boundary and the report is marked
// Truncated with what it left out; the result is always a whole JSON
// document. Fit does not change r, so calling it again gives the same.
func (r *DiffReport) Fit(limit int) (DiffReport, []byte, error) {
	base := *r
	differ := make([]DiffEntry, 0, len(r.Entries))
	for _, e := range r.Entries {
		if e.State == DiffInSync {
			base.InSyncEntries++
			continue
		}
		differ = append(differ, e)
	}
	entries, claims := differ, slices.Clone(r.ExtraClaims)
	build := func(ne, nc int) DiffReport {
		c := base
		c.Entries, c.ExtraClaims = entries[:ne], claims[:nc]
		c.OmittedEntries, c.OmittedExtraClaims = r.OmittedEntries+len(entries)-ne, r.OmittedExtraClaims+len(claims)-nc
		c.Truncated = r.Truncated || c.OmittedEntries > 0 || c.OmittedExtraClaims > 0
		return c
	}
	encode := func(ne, nc int) ([]byte, error) {
		c := build(ne, nc)
		b, err := json.Marshal(&c)
		if err != nil {
			return nil, err
		}
		return append(b, '\n'), nil
	}
	b, err := encode(len(entries), len(claims))
	if err != nil {
		return DiffReport{}, nil, err
	}
	if len(b) <= limit {
		return build(len(entries), len(claims)), b, nil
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
		return DiffReport{}, nil, fmt.Errorf("%w (%d bytes)", ErrDiffTooLarge, limit)
	}
	b, err = encode(ne, nc)
	if err != nil {
		return DiffReport{}, nil, err
	}
	return build(ne, nc), b, nil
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
//
// The key is split into words (at _, -, . and camelCase). It may hold a
// secret when a word names one (password, secret, token, a compound like
// authkey), whatever else the key says. Otherwise a key whose first word is
// the verb of a flag or a selector (send_community, match_ext_community)
// does not hold one, nor does lacp_key, the LACP aggregation key; any other
// key with the word community (an SNMP community string) or whose last word
// is key does. When in doubt, it is redacted.
func secretKey(k string) bool {
	words := keyWords(k)
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		switch w {
		case "password", "passwd", "passphrase", "secret", "secrets", "token", "psk",
			"authkey", "privkey", "sharedkey", "tacacskey", "radiuskey":
			return true
		}
	}
	switch words[0] {
	case "send", "match":
		if len(words) > 1 {
			return false
		}
	}
	if strings.Join(words, "_") == "lacp_key" {
		return false
	}
	for _, w := range words {
		if strings.HasSuffix(w, "community") {
			return true
		}
	}
	return words[len(words)-1] == "key"
}

// keyWords splits a JSON key into lower-case words.
func keyWords(k string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(k)
	for i, c := range runes {
		switch {
		case c == '_' || c == '-' || c == '.' || c == ' ' || c == '@':
			flush()
			continue
		case unicode.IsUpper(c) && i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(runes[i-1]))):
			flush()
		}
		cur = append(cur, c)
	}
	flush()
	return words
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
