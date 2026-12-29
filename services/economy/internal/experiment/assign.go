package experiment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
)

// Buckets is how many buckets an experiment's players are hashed into. A variant's weight is a
// number of buckets, so a weight of 100 is 1% of players and the weights of one experiment add
// up to at most Buckets.
const Buckets = 10000

// Bucket is the bucket in [0, Buckets) that playerID falls into for an experiment salted with
// salt (design/37 §5). It is the whole assignment: stable for as long as the salt is, the same
// in every service and SDK that implements it, and kept in no table.
//
// The exact computation, which every other implementation must reproduce byte for byte:
//
//  1. key = the UTF-8 bytes of salt, message = the UTF-8 bytes of playerID. Neither is
//     normalised, trimmed, case-folded or terminated; the strings are used as stored.
//  2. mac = HMAC-SHA256(key, message), 32 bytes.
//  3. v = the first 8 bytes of mac read as an unsigned 64-bit big-endian integer.
//  4. bucket = v mod 10000.
//
// 2^64 is not a multiple of 10000, so the low 1616 buckets are each more likely than the others
// by 1 part in 1.8·10^15, which no experiment can observe. testdata/experiment_assignment_vectors.json
// at the repository root holds fixed (salt, player id) → bucket pairs for other implementations
// to check themselves against.
func Bucket(salt, playerID string) int {
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(playerID))
	sum := mac.Sum(nil)
	return int(binary.BigEndian.Uint64(sum[:8]) % Buckets)
}

// VariantForBucket is the variant that owns bucket b, or "" when b is in no variant (the
// experiment covers fewer than all buckets, and this player is not enrolled).
//
// Variants own consecutive ranges in declaration order: the first variant owns
// [0, w1), the second [w1, w1+w2), and so on. Appending a variant therefore takes buckets only
// from the unassigned range above the last one, and no player already in a variant moves,
// provided the earlier variants' weights are unchanged. Changing an earlier variant's weight
// does move the players of every later variant; design/37 §5.2 says how to ramp instead.
func VariantForBucket(variants []Variant, b int) string {
	if b < 0 {
		return ""
	}
	end := 0
	for _, v := range variants {
		end += v.Weight
		if b < end {
			return v.ID
		}
	}
	return ""
}

// Assign is the variant player playerID is in for experiment d, or "" when the player's
// bucket is in none. It does not check eligibility or the experiment's window; the caller does
// (eligibility is a later part of design/37).
func Assign(d Definition, playerID string) string {
	return VariantForBucket(d.Variants, Bucket(d.Salt, playerID))
}
