package transcode

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

// equalJSONDocuments compares already validated JSON documents without losing
// numeric precision or mistaking replacement characters for original text.
// Object ordering, whitespace and equivalent number spellings do not matter.
func equalJSONDocuments(a, b []byte) (bool, error) {
	if bytes.Equal(a, b) {
		return true, nil
	}
	if !jsonStringsDecodeLosslessly(a) || !jsonStringsDecodeLosslessly(b) {
		return false, nil
	}
	var values [2]any
	for i, raw := range [][]byte{a, b} {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&values[i]); err != nil {
			return false, err
		}
	}
	return equalJSONValues(values[0], values[1]), nil
}

// jsonStringsDecodeLosslessly checks that encoding/json can decode every
// string in an already validated JSON document without replacing source characters.
// Escaped backslashes are skipped, so a literal "\\ud800" is ordinary text;
// a high-surrogate escape must be followed immediately by a low-surrogate
// escape. The scan covers property names as well as string values and takes
// work proportional to the schema bytes, never the values they describe.
func jsonStringsDecodeLosslessly(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	unicodeEscape := func(at int) (uint16, bool) {
		if len(raw)-at < 6 || raw[at] != '\\' || raw[at+1] != 'u' {
			return 0, false
		}
		var value uint16
		for _, digit := range raw[at+2 : at+6] {
			value <<= 4
			switch {
			case digit >= '0' && digit <= '9':
				value |= uint16(digit - '0')
			case digit >= 'a' && digit <= 'f':
				value |= uint16(digit-'a') + 10
			case digit >= 'A' && digit <= 'F':
				value |= uint16(digit-'A') + 10
			default:
				return 0, false
			}
		}
		return value, true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		if raw[i+1] != 'u' {
			i++ // Skip both bytes of an ordinary JSON escape.
			continue
		}
		code, ok := unicodeEscape(i)
		if !ok {
			return false
		}
		switch {
		case code >= 0xD800 && code <= 0xDBFF:
			low, ok := unicodeEscape(i + 6)
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 11 // Both six-byte escapes, excluding the loop's increment.
		case code >= 0xDC00 && code <= 0xDFFF:
			return false
		default:
			i += 5 // One six-byte escape, excluding the loop's increment.
		}
	}
	return true
}

// equalJSONValues compares decoded JSON values with exact numeric equality.
// Only json.Number needs special handling; every other value is compared with
// reflect.DeepEqual (the decoder already produced maps/slices/strings/bools).
func equalJSONValues(a, b any) bool {
	switch av := a.(type) {
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		return equalJSONNumberLexemes(string(av), string(bv))
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for key, value := range av {
			other, present := bv[key]
			if !present || !equalJSONValues(value, other) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !equalJSONValues(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

// equalJSONNumberLexemes compares two JSON number tokens by value without
// expanding client-supplied exponents. A token is normalized to a sign, its
// significant digits with trailing zeros removed, and a signed decimal
// exponent string. Even enormous exponents need work only proportional to
// their spelling: numeric values and powers of ten are never materialized.
func equalJSONNumberLexemes(a, b string) bool {
	if a == b {
		return true
	}
	an, aok := parseJSONNumber(a)
	bn, bok := parseJSONNumber(b)
	if !aok || !bok {
		// A decode-validated schema cannot hold a non-number here; never
		// claim equality for a token that cannot be normalized.
		return false
	}
	return an == bn
}

// parseJSONNumber normalizes a JSON number lexeme into a sign, significant
// digits (trailing zeros removed) and a decimal exponent. The exponent is a
// normalized signed digit string, adjusted only by the mantissa's fractional
// length and removed trailing zeros. Those lengths fit int on every platform;
// the exponent's magnitude need not. Time and space are linear in the lexeme.
func parseJSONNumber(lexeme string) (canonicalJSONNumber, bool) {
	var out canonicalJSONNumber
	if lexeme == "" {
		return out, false
	}
	if lexeme[0] == '-' {
		out.sign = "-"
		lexeme = lexeme[1:]
	} else if lexeme[0] == '+' {
		return out, false // JSON numbers never carry a leading +
	}
	if lexeme == "" {
		return out, false
	}
	exponent := "0"
	if i := strings.IndexAny(lexeme, "eE"); i >= 0 {
		exp, ok := normalizeJSONExponent(lexeme[i+1:])
		if !ok {
			return out, false
		}
		exponent = exp
		lexeme = lexeme[:i]
	}
	mantissa := lexeme
	fractionDigits := 0
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		fractionDigits = len(mantissa) - i - 1
		mantissa = mantissa[:i] + mantissa[i+1:]
	}
	digits := strings.TrimLeft(mantissa, "0")
	if digits == "" {
		// Every zero is the same number, regardless of sign or exponent.
		return canonicalJSONNumber{digits: "0", exponent: "0"}, true
	}
	trimmed := strings.TrimRight(digits, "0")
	out.digits = trimmed
	// Both counts are nonnegative and bounded by the mantissa length, so
	// their difference cannot overflow int, including on 32-bit targets.
	out.exponent = adjustJSONExponent(exponent, len(digits)-len(trimmed)-fractionDigits)
	return out, true
}

// normalizeJSONExponent removes an optional plus and leading zeros, and
// canonicalizes either signed zero to "0", without parsing the magnitude.
func normalizeJSONExponent(lexeme string) (string, bool) {
	if lexeme == "" {
		return "", false
	}
	negative := false
	if lexeme[0] == '-' || lexeme[0] == '+' {
		negative = lexeme[0] == '-'
		lexeme = lexeme[1:]
	}
	if lexeme == "" {
		return "", false
	}
	for _, digit := range lexeme {
		if digit < '0' || digit > '9' {
			return "", false
		}
	}
	lexeme = strings.TrimLeft(lexeme, "0")
	if lexeme == "" {
		return "0", true
	}
	if negative {
		return "-" + lexeme, true
	}
	return lexeme, true
}

// adjustJSONExponent adds a bounded mantissa-length adjustment to a normalized
// exponent. Decimal carry/borrow touches each input digit at most once, and
// the result has at most one extra digit. No work depends on the exponent's value.
func adjustJSONExponent(exponent string, adjustment int) string {
	if adjustment == 0 {
		return exponent
	}
	change := strconv.Itoa(adjustment)
	exponentNegative, changeNegative := exponent[0] == '-', change[0] == '-'
	if exponentNegative {
		exponent = exponent[1:]
	}
	if changeNegative {
		change = change[1:]
	}
	negative := exponentNegative
	var digits string
	if exponentNegative == changeNegative {
		digits = addJSONDecimalDigits(exponent, change)
	} else {
		// Normalized unsigned decimals compare by length, then lexically.
		order := 0
		switch {
		case len(exponent) < len(change):
			order = -1
		case len(exponent) > len(change):
			order = 1
		default:
			order = strings.Compare(exponent, change)
		}
		switch {
		case order == 0:
			return "0"
		case order > 0:
			digits = subtractJSONDecimalDigits(exponent, change)
		default:
			digits = subtractJSONDecimalDigits(change, exponent)
			negative = changeNegative
		}
	}
	if negative {
		return "-" + digits
	}
	return digits
}

// addJSONDecimalDigits adds normalized unsigned decimal strings.
func addJSONDecimalDigits(a, b string) string {
	out := make([]byte, max(len(a), len(b))+1)
	i, j, carry := len(a)-1, len(b)-1, 0
	for k := len(out) - 1; k >= 0; k-- {
		value := carry
		if i >= 0 {
			value += int(a[i] - '0')
			i--
		}
		if j >= 0 {
			value += int(b[j] - '0')
			j--
		}
		out[k] = byte(value%10) + '0'
		carry = value / 10
	}
	if out[0] == '0' {
		out = out[1:]
	}
	return string(out)
}

// subtractJSONDecimalDigits subtracts normalized unsigned decimals with a > b.
func subtractJSONDecimalDigits(a, b string) string {
	out := make([]byte, len(a))
	j, borrow := len(b)-1, 0
	for i := len(a) - 1; i >= 0; i-- {
		value := int(a[i]-'0') - borrow
		if j >= 0 {
			value -= int(b[j] - '0')
			j--
		}
		borrow = 0
		if value < 0 {
			value += 10
			borrow = 1
		}
		out[i] = byte(value) + '0'
	}
	return strings.TrimLeft(string(out), "0")
}
