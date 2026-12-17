package codes

import (
	"crypto/rand"
	"math/big"
	"strings"
	"unicode"
)

const (
	Alphabet   = "0123456789ABCDEFGHJKMNPQRSTUVWXYZ"
	CodeLength = 6
)

func NewCode() string {
	var sb strings.Builder
	sb.Grow(CodeLength)
	alphaLen := big.NewInt(int64(len(Alphabet)))
	for i := 0; i < CodeLength; i++ {
		idx, err := rand.Int(rand.Reader, alphaLen)
		if err != nil {
			sb.WriteByte(Alphabet[0])
			continue
		}
		sb.WriteByte(Alphabet[idx.Int64()])
	}
	return sb.String()
}

func Normalise(code string) string {
	var sb strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			continue
		}
		switch r {
		case 'I', 'L':
			sb.WriteByte('1')
		case 'O':
			sb.WriteByte('0')
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func IsValid(code string) bool {
	if len(code) != CodeLength {
		return false
	}
	for i := 0; i < len(code); i++ {
		if !strings.ContainsRune(Alphabet, rune(code[i])) {
			return false
		}
	}
	return true
}
