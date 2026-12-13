package security

import "encoding/binary"

// CipherContext is what a sealed value is bound to: a value sealed under one
// opens only when the same one is given again. It is authenticated with the
// ciphertext — not encrypted, not stored.
//
// It is made of ordered parts whose meaning is the caller's alone. Two
// contexts are the same exactly when they have the same parts in the same
// order, an empty part included: ("a", "") is not ("a"). The zero value has
// no part and is refused by the cipher, so a context cannot be left out.
type CipherContext struct {
	bound []byte // every part with its length in front, in order
	named bool   // at least one part is not empty
}

// NewCipherContext is the context of parts, in that order. Whoever seals a
// kind of value builds its context in one place, so that sealing and opening
// cannot differ.
func NewCipherContext(parts ...string) CipherContext {
	size := 0
	for _, part := range parts {
		size += len(part) + binary.MaxVarintLen64
	}
	cc := CipherContext{bound: make([]byte, 0, size)}
	for _, part := range parts {
		cc.bound = binary.AppendUvarint(cc.bound, uint64(len(part)))
		cc.bound = append(cc.bound, part...)
		cc.named = cc.named || part != ""
	}
	return cc
}
