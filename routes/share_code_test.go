package routes

import "testing"

func TestShareCodeMatchesClient(t *testing.T) {
	// These exact codes were produced by the app's utils/shareCode.ts — the Go
	// codec MUST match or shared links won't resolve.
	cases := []struct {
		kind string
		id   uint32
		code string
	}{
		{"sale", 14, "0X5M639"},
		{"sale", 15, "2SKFZSD"},
		{"rent", 14, "3C934GT"},
		{"land", 9999, "2YWXKMF"},
		{"sale", 1, "0BHAR3N"},
	}
	for _, c := range cases {
		got := EncodeShareCode(c.kind, c.id)
		if got != c.code {
			t.Errorf("encode(%s,%d) = %q, want %q (client parity broken)", c.kind, c.id, got, c.code)
		}
		k, id, ok := DecodeShareCode(c.code)
		if !ok || k != c.kind || id != c.id {
			t.Errorf("decode(%q) = (%s,%d,%v), want (%s,%d,true)", c.code, k, id, ok, c.kind, c.id)
		}
	}
	// numeric back-compat
	if k, id, ok := DecodeShareCode("14"); !ok || k != "sale" || id != 14 {
		t.Errorf("numeric back-compat failed: %s %d %v", k, id, ok)
	}
}
