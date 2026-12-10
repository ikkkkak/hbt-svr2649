package routes

import (
	"fmt"
	"strconv"
	"strings"
)

// Opaque share-code codec — MUST stay byte-for-byte identical to the app's
// utils/shareCode.ts (same alphabet, same MUL) so codes encoded on the device
// decode here on the /p/:code OG route (and vice-versa).

const shareAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford-ish base32
const shareCodeLen = 7
const shareMul uint32 = 0x9e3779b1 // odd ⇒ invertible mod 2^32

var shareMulInv = modInverse32(shareMul)

var shareKindCode = map[string]uint32{"sale": 1, "rent": 2, "land": 3}
var shareCodeKind = map[uint32]string{1: "sale", 2: "rent", 3: "land"}

// modInverse32 returns a^-1 mod 2^32 for odd a (extended Euclid).
func modInverse32(a uint32) uint32 {
	var t, newT int64 = 0, 1
	var r, newR int64 = 1 << 32, int64(a)
	for newR != 0 {
		q := r / newR
		t, newT = newT, t-q*newT
		r, newR = newR, r-q*newR
	}
	if t < 0 {
		t += 1 << 32
	}
	return uint32(t)
}

// EncodeShareCode turns (kind, id) into an opaque 7-char code.
func EncodeShareCode(kind string, id uint32) string {
	kc, ok := shareKindCode[kind]
	if !ok || id == 0 || id >= (1<<30) {
		return fmt.Sprintf("%d", id)
	}
	scrambled := (id*4 + kc) * shareMul // uint32 overflow = mod 2^32
	var b [shareCodeLen]byte
	n := scrambled
	for i := shareCodeLen - 1; i >= 0; i-- {
		b[i] = shareAlphabet[n&31]
		n /= 32
	}
	return string(b[:])
}

// DecodeShareCode reverses EncodeShareCode. Also accepts a bare numeric id
// (back-compat with older /property-sale/:id style links).
func DecodeShareCode(code string) (kind string, id uint32, ok bool) {
	if n, err := strconv.ParseUint(code, 10, 32); err == nil {
		if n > 0 {
			return "sale", uint32(n), true
		}
		return "", 0, false
	}
	if len(code) != shareCodeLen {
		return "", 0, false
	}
	var n uint32
	for _, ch := range strings.ToUpper(code) {
		idx := strings.IndexRune(shareAlphabet, ch)
		if idx < 0 {
			return "", 0, false
		}
		n = n*32 + uint32(idx)
	}
	payload := n * shareMulInv
	k, kok := shareCodeKind[payload&3]
	pid := payload >> 2
	if !kok || pid == 0 {
		return "", 0, false
	}
	return k, pid, true
}
