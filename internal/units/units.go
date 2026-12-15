// Package units parses docker-style size and duration strings.
package units

import (
	"fmt"
	"strconv"
	"strings"
)

// RAMInBytes parses a human-readable size like docker: "512m", "1g", "1gb",
// "1048576", "512M", "2G". Returns bytes. m = MiB, g = GiB (docker semantics).
func RAMInBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	lower := strings.ToLower(s)
	switch {
	case strings.HasSuffix(lower, "gb"):
		mult, lower = 1024*1024*1024, strings.TrimSuffix(lower, "gb")
	case strings.HasSuffix(lower, "mb"):
		mult, lower = 1024*1024, strings.TrimSuffix(lower, "mb")
	case strings.HasSuffix(lower, "kb"):
		mult, lower = 1024, strings.TrimSuffix(lower, "kb")
	case strings.HasSuffix(lower, "b"):
		mult, lower = 1, strings.TrimSuffix(lower, "b")
	case strings.HasSuffix(lower, "g"):
		mult, lower = 1024*1024*1024, strings.TrimSuffix(lower, "g")
	case strings.HasSuffix(lower, "m"):
		mult, lower = 1024*1024, strings.TrimSuffix(lower, "m")
	case strings.HasSuffix(lower, "k"):
		mult, lower = 1024, strings.TrimSuffix(lower, "k")
	}
	v, err := strconv.ParseFloat(lower, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(v * float64(mult)), nil
}

// HumanSize renders bytes like docker: "1.234GB", "45.6MB", "512B".
func HumanSize(b int64) string {
	f := float64(b)
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d%s", b, units[0])
	}
	return fmt.Sprintf("%.2f%s", f, units[i])
}

// HumanBytesBinary renders like docker images SIZE column (MiB/GiB).
func HumanBytesBinary(b int64) string {
	f := float64(b)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d%s", b, units[0])
	}
	return fmt.Sprintf("%.1f%s", f, units[i])
}

// Seconds parses a docker duration like "10", "10s", "1m30s", "500ms".
func Seconds(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	total := 0.0
	num := ""
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '.' {
			num += string(c)
			continue
		}
		// read unit
		unit := ""
		j := i
		for j < len(s) && !(s[j] >= '0' && s[j] <= '9') && s[j] != '.' {
			unit += string(s[j])
			j++
		}
		v, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		switch strings.ToLower(unit) {
		case "h":
			total += v * 3600
		case "m":
			total += v * 60
		case "", "s":
			total += v
		case "ms":
			total += v / 1000
		case "us", "µs":
			total += v / 1e6
		case "ns":
			total += v / 1e9
		default:
			return 0, fmt.Errorf("invalid duration unit %q", unit)
		}
		num = ""
		i = j - 1
	}
	if num != "" {
		v, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		total += v
	}
	if total < 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return int(total), nil
}
