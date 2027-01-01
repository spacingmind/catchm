// Package pairsync copies a whole CatchM library between two computers
// that are both open, paired by a short one-time code. The server only
// relays encrypted messages between them and stores nothing. See
// docs/plans/completed/pair-sync.md for the design.
package pairsync

import (
	"crypto/rand"
	"strings"
	"time"
)

// CodeTTL is how long a code waits for the other computer.
const CodeTTL = 10 * time.Minute

// alphabet has 32 unambiguous characters (no I, O, 0, 1), so a random
// byte maps onto one with no bias.
const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

const (
	roomLen   = 4
	secretLen = 4
)

// Code is what the user reads from one computer and types into the
// other. The room half goes to the relay so the two can meet; the secret
// half never leaves them. Its ~1 million values are enough because the
// key exchange allows one guess per code (see handshake).
type Code struct {
	room, secret string
}

// NewCode returns a random code.
func NewCode() Code {
	b := make([]byte, roomLen+secretLen)
	_, _ = rand.Read(b) // never fails (crypto/rand aborts instead)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return Code{room: string(b[:roomLen]), secret: string(b[roomLen:])}
}

// ParseCode reads a typed code: case, spaces and dashes don't matter.
func ParseCode(s string) (Code, error) {
	s = strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "\u2013", "", "\u2014", "").Replace(strings.TrimSpace(s)))
	if len(s) != roomLen+secretLen || strings.Trim(s, alphabet) != "" {
		return Code{}, ErrBadCode
	}
	return Code{room: s[:roomLen], secret: s[roomLen:]}, nil
}

// String formats the code for display: ABCD-EFGH.
func (c Code) String() string { return c.room + "-" + c.secret }
