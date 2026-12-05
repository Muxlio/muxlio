// Package identity issues compact, URL-safe Muxlio identifiers.
package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const size = 12

// New allocates an opaque 16-character identifier from 12 random bytes.
// IDs never start with a CLI flag marker.
func New() string {
	var raw [size]byte
	for {
		// The supported Go runtime stops the process if its RNG fails.
		if _, err := rand.Read(raw[:]); err != nil {
			panic(fmt.Errorf("muxlio: cannot generate a random identifier: %w", err))
		}
		id := base64.RawURLEncoding.EncodeToString(raw[:])
		if id[0] != '-' {
			return id
		}
	}
}

// Derive reproduces an identifier from a kind and an ordered set of fields.
// Length prefixes prevent field boundaries from becoming ambiguous.
func Derive(kind string, fields ...string) string {
	data := appendField(nil, "muxlio-identity-v1")
	data = appendField(data, kind)
	for _, field := range fields {
		data = appendField(data, field)
	}
	sum := sha256.Sum256(data)
	for {
		id := base64.RawURLEncoding.EncodeToString(sum[:size])
		if id[0] != '-' {
			return id
		}
		sum = sha256.Sum256(sum[:])
	}
}

func appendField(dst []byte, value string) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(value))), value...)
}

// IsCompact distinguishes newly issued IDs from existing structured IDs.
// If custom run IDs are introduced, reserve this format for generated IDs or store an explicit format version.
func IsCompact(id string) bool {
	if len(id) != base64.RawURLEncoding.EncodedLen(size) {
		return false
	}
	var raw [size]byte
	n, err := base64.RawURLEncoding.Decode(raw[:], []byte(id))
	return err == nil && n == size
}

// ErrConflict is returned when an allocated ID is already in use.
var ErrConflict = errors.New("muxlio: generated identifier already in use")

// Allocate retries an insertion if the storage layer reports an ID collision.
func Allocate(insert func(string) error) (string, error) {
	for range 8 {
		id := New()
		err := insert(id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, ErrConflict) {
			return "", err
		}
	}
	return "", ErrConflict
}

// EscapeComponent escapes both the delimiter and its escape character so component boundaries
// cannot be forged by accepted node IDs or scope values. Keep ScopePath readable
// and separate from its durable ID encoding (including recursive depth markers).
func EscapeComponent(value string) string {
	return strings.NewReplacer("%", "%25", ":", "%3A").Replace(value)
}

// Activation returns the durable ID of a node in a run and scope.
func Activation(runID string, scope []string, nodeID string) string {
	if IsCompact(runID) {
		fields := make([]string, 0, len(scope)+2)
		fields = append(fields, runID, nodeID)
		fields = append(fields, scope...)
		return Derive("activation", fields...)
	}
	parts := make([]string, 0, len(scope)+2)
	parts = append(parts, EscapeComponent(runID))
	for _, part := range scope {
		parts = append(parts, EscapeComponent(part))
	}
	parts = append(parts, EscapeComponent(nodeID))
	return strings.Join(parts, ":")
}

// Attempt returns the durable ID of a logical retry.
func Attempt(actID string, retryNumber int) string {
	if IsCompact(actID) {
		return Derive("attempt", actID, strconv.Itoa(retryNumber))
	}
	return fmt.Sprintf("%s-attempt-%d", actID, retryNumber)
}

// Timer returns the durable timer ID for an activation.
func Timer(activationID string) string {
	if IsCompact(activationID) {
		return Derive("timer", activationID)
	}
	return activationID + ":timer"
}
