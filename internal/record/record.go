// Package record defines what is written in the event log. Several services read
// it, so this is a contract between them.
package record

import "encoding/json"

// Record is one entry. The log is kept forever, so old entries must stay readable:
// add fields freely, but never rename or reuse one.
type Record struct {
	X     int    `json:"x"`
	Y     int    `json:"y"`
	Team  uint8  `json:"team"`
	Epoch uint64 `json:"epoch,omitempty"`
	N     uint64 `json:"n,omitempty"`     // lets the owner recognise its own pixels
	Claim bool   `json:"claim,omitempty"` // a new owner taking over, not a pixel
	// Player is an ID and never a name: nothing can be erased from this log, so
	// nothing personal belongs in it. Pixels from before logins have none.
	Player string `json:"player,omitempty"`
	At     int64  `json:"at,omitempty"` // when, in Unix milliseconds
}

func (r Record) Encode() []byte {
	b, _ := json.Marshal(r) // strings and numbers only: cannot fail
	return b
}

func Decode(data []byte) (r Record, err error) {
	err = json.Unmarshal(data, &r)
	return r, err
}

// Counts reports whether a record is valid after a claim with epoch latest has
// been read. This is the fence: writes by an owner who was replaced are skipped,
// and every reader of the log has to skip the same ones.
func (r Record) Counts(latest uint64) bool { return r.Epoch >= latest }
