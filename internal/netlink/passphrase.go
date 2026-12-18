package netlink

import (
	"crypto/rand"
	"strings"
	"unicode/utf8"
)

// Generated pairing keys: keyGroups groups of keyGroupLen symbols from the
// RFC 4648 base32 alphabet (A-Z, 2-7), e.g. "K7QX-4MZA-...". Each symbol
// carries 5 bits, so a key has 7*4*5 = 140 bits of entropy, comfortably
// beyond any offline search (see "Security model" in crypto.go).
const (
	keyAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	keyGroups   = 7
	keyGroupLen = 4
	keySymbols  = keyGroups * keyGroupLen

	// strongPassphraseRunes is the length below which a human-chosen
	// passphrase triggers PassphraseStrengthWarning.
	strongPassphraseRunes = 16
)

// GenerateKey returns a fresh random pairing key (at least 128 bits of
// entropy) formatted for humans to read and type, e.g.
// "K7QX-4MZA-P2RT-...". Use the same key on both machines. When a node is
// configured with such a key, case, spaces, dashes and the look-alike digits
// 0, 1 and 8 (for O, I and B) do not matter.
func GenerateKey() string {
	var raw [keySymbols]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("netlink: crypto/rand failed: " + err.Error()) // never happens on supported OSes
	}
	var b strings.Builder
	b.Grow(keySymbols + keyGroups - 1)
	for i, r := range raw {
		if i > 0 && i%keyGroupLen == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(keyAlphabet[r&31]) // 256 is a multiple of 32: uniform
	}
	return b.String()
}

// ParsePairingKey validates a key entered during setup using the same
// normalization as the connection handshake.
func ParsePairingKey(s string) (string, bool) { return canonicalKey(s) }

// canonicalKey reports whether s is a GenerateKey-format key once case,
// separators and look-alike digits are normalized, and returns its
// canonical spelling. Both nodes apply it, so a key typed in lower case or
// without dashes still matches.
func canonicalKey(s string) (string, bool) {
	var sym []byte
	for _, r := range s {
		switch {
		case r == '-' || r == ' ' || r == '\t':
			continue
		case r >= 'a' && r <= 'z':
			r -= 'a' - 'A'
		case r == '0':
			r = 'O'
		case r == '1':
			r = 'I'
		case r == '8':
			r = 'B'
		}
		if r >= utf8.RuneSelf || strings.IndexByte(keyAlphabet, byte(r)) < 0 {
			return "", false
		}
		sym = append(sym, byte(r))
		if len(sym) > keySymbols {
			return "", false
		}
	}
	if len(sym) != keySymbols {
		return "", false
	}
	var b strings.Builder
	for i, c := range sym {
		if i > 0 && i%keyGroupLen == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(c)
	}
	return b.String(), true
}

// PassphraseStrengthWarning returns a non-empty, user-facing warning when
// pass is short or guessable (fewer than 16 characters, or very few distinct
// characters) and is not a GenerateKey-format key, and "" otherwise.
func PassphraseStrengthWarning(pass string) string {
	if _, ok := canonicalKey(pass); ok {
		return ""
	}
	distinct := make(map[rune]struct{})
	for _, r := range pass {
		distinct[r] = struct{}{}
	}
	if utf8.RuneCountInString(pass) >= strongPassphraseRunes && len(distinct) >= 8 {
		return ""
	}
	return "the passphrase is short or easy to guess. Anyone on the same network can record a " +
		"discovery beacon or a connection attempt and then test passphrase guesses offline, " +
		"as fast as their hardware allows, without being noticed; a guessed passphrase lets them " +
		"read and inject keystrokes in future sessions. Use at least 16 random characters, or " +
		"a generated pairing key"
}
