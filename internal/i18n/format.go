package i18n

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const nbsp = " "

// locale is how a language writes numbers, sizes and dates.
type locale struct {
	name      string // the language in its own words
	decimal   string
	group     string // thousands separator
	byteUnits []string
	percent   string // between the number and "%"
	date      string // time layout, without seconds
	zeroIsOne bool   // 0 takes the singular
}

var (
	iecUnits   = []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	octetUnits = []string{"o", "Kio", "Mio", "Gio", "Tio", "Pio"}
)

var locales = map[Lang]locale{
	EN: {name: "English", decimal: ".", group: ",", byteUnits: iecUnits, date: "2006-01-02"},
	FR: {name: "Français", decimal: ",", group: nbsp, byteUnits: octetUnits, percent: " ", date: "02/01/2006", zeroIsOne: true},
	ES: {name: "Español", decimal: ",", group: ".", byteUnits: iecUnits, percent: nbsp, date: "02/01/2006"},
	DE: {name: "Deutsch", decimal: ",", group: ".", byteUnits: iecUnits, percent: nbsp, date: "02.01.2006"},
}

// localeOf returns the conventions of lang, English for an unknown one.
func localeOf(lang Lang) locale {
	if l, ok := locales[lang]; ok {
		return l
	}
	return locales[Default]
}

// NativeName is the name of lang in that language ("Deutsch").
func NativeName(lang Lang) string { return localeOf(lang).name }

// DecimalSeparator is the decimal mark of lang.
func DecimalSeparator(lang Lang) string { return localeOf(lang).decimal }

// FormatNumber formats f with a fixed number of decimals, the decimal mark
// and the thousands grouping of lang (fr: "1 234,5" with a no-break space;
// en: "1,234.5"; es, de: "1.234,5").
func FormatNumber(lang Lang, f float64, digits int) string {
	s := strconv.FormatFloat(f, 'f', digits, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac, _ := strings.Cut(s, ".")
	group := localeOf(lang).group
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteString(group)
		}
		b.WriteRune(c)
	}
	out := b.String()
	if frac != "" {
		out += DecimalSeparator(lang) + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}

// ByteUnits returns the binary units from bytes up: fr "o Kio Mio ...", others "B KiB MiB ...".
func ByteUnits(lang Lang) []string { return slices.Clone(localeOf(lang).byteUnits) }

// FormatSize formats a byte count in binary units ("1,2 Gio", "1.2 GiB").
func FormatSize(lang Lang, n int64) string {
	units := ByteUnits(lang)
	if n < 1024 {
		return fmt.Sprintf("%d %s", max(n, 0), units[0])
	}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return FormatNumber(lang, f, 1) + " " + units[i]
}

// FormatSpeed formats bytes per second in binary units, like FormatSize
// ("12,3 Kio/s", "2,50 Mio/s"; en "KiB/s", "MiB/s"), switching to mebi from 1024 Ki.
func FormatSpeed(lang Lang, bps int64) string {
	units := ByteUnits(lang)
	k := float64(max(bps, 0)) / 1024
	if k >= 1024 {
		return FormatNumber(lang, k/1024, 2) + " " + units[2] + "/s"
	}
	return FormatNumber(lang, k, 1) + " " + units[1] + "/s"
}

// FormatRatio formats upload/size with two decimals; "—" when size is unknown.
func FormatRatio(lang Lang, up, size int64) string {
	if size <= 0 {
		return "—"
	}
	return FormatNumber(lang, float64(up)/float64(size), 2)
}

// FormatPercent formats a percentage (en "12.3%"; fr "12,3 %"; es, de with a
// no-break space).
func FormatPercent(lang Lang, pct float64, digits int) string {
	return FormatNumber(lang, pct, digits) + localeOf(lang).percent + "%"
}

// FormatDateTime formats t in its own location (en "2026-11-19 14:05", fr and es
// "19/11/2026 14:05", de "19.11.2026 14:05"), with seconds when withSeconds is set.
func FormatDateTime(lang Lang, t time.Time, withSeconds bool) string {
	layout := localeOf(lang).date + " 15:04"
	if withSeconds {
		layout += ":05"
	}
	return t.Format(layout)
}
