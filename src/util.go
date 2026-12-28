package ada

import (
	"fmt"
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

func formatAge(seconds int64) string {
	days, hours, minutes := seconds/86400, seconds%86400/3600, seconds%3600/60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm%ds", minutes, seconds%60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func shortDuration(ms int) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", max(ms, 0))
	}
	if ms < 10_000 {
		return FormatDecimal(float64(ms)/1000, 1) + "s"
	}
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	hours, minutes, seconds := ms/3_600_000, ms/60_000%60, ms/1000%60
	if hours > 0 {
		if minutes == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	if seconds == 0 {
		return fmt.Sprintf("%dm", minutes)
	}
	return fmt.Sprintf("%dm %ds", minutes, seconds)
}
