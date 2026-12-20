package whatsapp

import "strings"

// Mauritanian mobile numbers are 8 digits (first digit 2 = Chinguitel,
// 3 = Mattel, 4 = Mauritel). They may be stored or typed with the 222
// country code in front: 222XXXXXXXX, +222 XX XX XX XX, 00222XXXXXXXX.
//
// NormalizeMRPhone returns the WhatsApp/E.164 form without "+"
// ("222" + 8 digits) and true, or ("", false) when the input is not a valid
// Mauritanian mobile number. Nothing is guessed: 7- or 9-digit inputs are
// rejected rather than padded or truncated.
func NormalizeMRPhone(raw string) (string, bool) {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if r >= '٠' && r <= '٩' { // Arabic-Indic digits
			b.WriteRune('0' + (r - '٠'))
		}
	}
	d := b.String()
	d = strings.TrimPrefix(d, "00")

	var national string
	switch {
	case len(d) == 8:
		national = d
	case len(d) == 11 && strings.HasPrefix(d, "222"):
		national = d[3:]
	default:
		return "", false
	}
	switch national[0] {
	case '2', '3', '4':
		return "222" + national, true
	}
	return "", false
}

// DisplayMRPhone formats "222XXXXXXXX" as "+222 XX XX XX XX".
func DisplayMRPhone(e164 string) string {
	if len(e164) != 11 || !strings.HasPrefix(e164, "222") {
		return e164
	}
	n := e164[3:]
	return "+222 " + n[0:2] + " " + n[2:4] + " " + n[4:6] + " " + n[6:8]
}
