package service

import (
	"crypto/rand"
	"fmt"
)

// newCallID mints a call id: a random UUID, generated with the same primitive
// the peer envelope and the datastore use (a duplicate id is the correlation
// and dedup key, so the source of randomness must be strong).
func newCallID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("service: generate call id: %v", err)) // crypto/rand failure is unrecoverable
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
