package ada

import (
	"math/big"
	"strconv"
	"strings"
)

func ASCIILower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func HumanTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return FormatDecimal(float64(n)/1_000_000, 1) + "M"
	case n >= 1_000:
		return FormatDecimal(float64(n)/1_000, 1) + "k"
	default:
		return strconv.Itoa(n)
	}
}

// FormatDecimal rounds the shortest decimal representation, with halves rounded away from zero.
func FormatDecimal(value float64, places int) string {
	decimal := strconv.FormatFloat(value, 'g', -1, 64)
	if decimal != "-0" {
		if exact, ok := new(big.Rat).SetString(decimal); ok {
			return exact.FloatString(places)
		}
	}
	return strconv.FormatFloat(value, 'f', places, 64)
}
