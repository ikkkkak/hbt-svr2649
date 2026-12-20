package whatsapp

import "testing"

func TestNormalizeMRPhone(t *testing.T) {
	ok := map[string]string{
		"22345678":         "22222345678",
		"36123456":         "22236123456",
		"46123456":         "22246123456",
		"22246123456":      "22246123456",
		"+222 46 12 34 56": "22246123456",
		"00222 36123456":   "22236123456",
		"4612-3456":        "22246123456",
		"٤٦١٢٣٤٥٦":         "22246123456",
	}
	for in, want := range ok {
		got, valid := NormalizeMRPhone(in)
		if !valid || got != want {
			t.Errorf("NormalizeMRPhone(%q) = %q,%v want %q", in, got, valid, want)
		}
	}
	bad := []string{"", "1234567", "123456789", "56123456", "06123456", "22256123456", "33346123456", "2224612345"}
	for _, in := range bad {
		if got, valid := NormalizeMRPhone(in); valid {
			t.Errorf("NormalizeMRPhone(%q) = %q, want invalid", in, got)
		}
	}
	if DisplayMRPhone("22246123456") != "+222 46 12 34 56" {
		t.Errorf("DisplayMRPhone wrong: %s", DisplayMRPhone("22246123456"))
	}
}
