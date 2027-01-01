package pairsync

import (
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"filippo.io/cpace"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const protocolLabel = "catchm-pair-v1"

// channel is the encrypted connection between the two computers. Each
// direction has its own key and a counter nonce, so the relay can't read,
// change, replay, drop or reorder messages without the next open failing.
// Not safe for concurrent sends, or concurrent receives.
type channel struct {
	t             transport
	out, in       cipher.AEAD
	outSeq, inSeq uint64
}

// handshake turns the code's short secret into a strong shared key with
// CPace, a password-authenticated key exchange. Someone in the middle,
// the relay included, learns nothing to test guesses against offline:
// each code gives them one guess, and a wrong one ends the pairing.
func handshake(t transport, code Code, host bool) (*channel, error) {
	info := cpace.NewContextInfo(roleHost, roleGuest, []byte(protocolLabel+"|"+code.room))
	var key []byte
	if host {
		msgA, state, err := cpace.Start(code.secret, info)
		if err != nil {
			return nil, err
		}
		if err := t.Write(msgA); err != nil {
			return nil, err
		}
		msgB, err := t.Read()
		if err != nil {
			return nil, err
		}
		if key, err = state.Finish(msgB); err != nil {
			return nil, ErrWrongCode
		}
	} else {
		msgA, err := t.Read()
		if err != nil {
			return nil, err
		}
		msgB, k, err := cpace.Exchange(code.secret, info, msgA)
		if err != nil {
			return nil, ErrWrongCode
		}
		if err := t.Write(msgB); err != nil {
			return nil, err
		}
		key = k
	}

	hostKey, err := directionKey(key, roleHost)
	if err != nil {
		return nil, err
	}
	guestKey, err := directionKey(key, roleGuest)
	if err != nil {
		return nil, err
	}
	c := &channel{t: t, out: hostKey, in: guestKey}
	if !host {
		c.out, c.in = guestKey, hostKey
	}

	// Prove both have the same key before anything else is said.
	if err := c.send([]byte(protocolLabel)); err != nil {
		return nil, err
	}
	msg, err := t.Read()
	if err != nil {
		return nil, err
	}
	if plain, err := c.open(msg); err != nil || string(plain) != protocolLabel {
		return nil, ErrWrongCode
	}
	return c, nil
}

func directionKey(secret []byte, role string) (cipher.AEAD, error) {
	k := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, []byte(protocolLabel+"/"+role)), k); err != nil {
		return nil, err
	}
	return chacha20poly1305.New(k)
}

func nonce(seq uint64) []byte {
	n := make([]byte, chacha20poly1305.NonceSize)
	binary.BigEndian.PutUint64(n[4:], seq)
	return n
}

func (c *channel) send(plain []byte) error {
	msg := c.out.Seal(nil, nonce(c.outSeq), plain, nil)
	c.outSeq++
	return c.t.Write(msg)
}

func (c *channel) open(msg []byte) ([]byte, error) {
	plain, err := c.in.Open(nil, nonce(c.inSeq), msg, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errProtocol, err)
	}
	c.inSeq++
	return plain, nil
}

func (c *channel) recv() ([]byte, error) {
	msg, err := c.t.Read()
	if err != nil {
		return nil, err
	}
	return c.open(msg)
}
