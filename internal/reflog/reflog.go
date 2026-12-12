// Package reflog is the format of ref_log.updates (design §4): the ref changes committed at
// one generation, which replicas replay with Apply.
package reflog

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Update is one ref change. Old and New are lowercase hex object ids; an empty string means
// the ref is absent (a create has no Old, a delete no New).
type Update struct {
	Name string `json:"name"`
	Old  string `json:"old,omitempty"`
	New  string `json:"new,omitempty"`
}

// FromRaw builds an Update from raw object ids, where nil or all-zero means absent.
func FromRaw(name string, oldID, newID []byte) Update {
	return Update{Name: name, Old: hexOrEmpty(oldID), New: hexOrEmpty(newID)}
}

func hexOrEmpty(b []byte) string {
	for _, c := range b {
		if c != 0 {
			return hex.EncodeToString(b)
		}
	}
	return ""
}

// Encode returns the jsonb value for ref_log.updates.
func Encode(u []Update) ([]byte, error) { return json.Marshal(u) }

// Decode parses ref_log.updates and checks each object id.
func Decode(b []byte) ([]Update, error) {
	var u []Update
	if err := json.Unmarshal(b, &u); err != nil {
		return nil, fmt.Errorf("reflog: %w", err)
	}
	for _, x := range u {
		for _, id := range []string{x.Old, x.New} {
			if id == "" {
				continue
			}
			if (len(id) != 40 && len(id) != 64) || strings.ToLower(id) != id {
				return nil, fmt.Errorf("reflog: bad object id %q for %s", id, x.Name)
			}
			if _, err := hex.DecodeString(id); err != nil {
				return nil, fmt.Errorf("reflog: bad object id %q for %s", id, x.Name)
			}
		}
		if x.Old == "" && x.New == "" {
			return nil, fmt.Errorf("reflog: %s has neither old nor new", x.Name)
		}
	}
	return u, nil
}
