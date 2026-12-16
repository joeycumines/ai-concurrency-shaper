package transcode

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
)

var vacuousBoundKeys = map[string]struct{}{
	"minimum":          {},
	"maximum":          {},
	"exclusiveMinimum": {},
	"exclusiveMaximum": {},
}

// dropVacuousNumericBounds removes bounds admitting every finite float64,
// the compatibility domain used by zod's number schemas. This is not a
// claim of equivalence over arbitrary-precision JSON numbers. All unrelated
// bytes, including literal data and extensions, survive.
func dropVacuousNumericBounds(raw json.RawMessage) (json.RawMessage, bool, error) {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte("imum")) && !bytes.Contains(raw, []byte(`\u`))) {
		return raw, false, nil
	}
	document, err := readSchemaDocument(raw)
	if err != nil {
		return raw, false, err
	}
	var edits []schemaEdit
	for _, node := range document.nodes {
		edits = append(edits, node.removeMembers(func(member schemaMember) bool {
			_, bound := vacuousBoundKeys[member.name]
			if !bound {
				return false
			}
			key, value := member.name, raw[member.value.start:member.value.end]
			// Draft 4 pairs a boolean exclusivity flag with minimum/maximum.
			// Judge the pair together, and remove both members when vacuous:
			// a leftover flag would violate that draft's dependency rule.
			if key == "exclusiveMinimum" || key == "exclusiveMaximum" {
				flag := bytes.TrimSpace(value)
				if bytes.Equal(flag, []byte("true")) || bytes.Equal(flag, []byte("false")) {
					inclusive := "minimum"
					if key == "exclusiveMaximum" {
						inclusive = "maximum"
					}
					paired := node.member(inclusive)
					if paired == nil {
						return false
					}
					value = raw[paired.value.start:paired.value.end]
					if bytes.Equal(flag, []byte("false")) {
						key = inclusive
					}
				}
			} else {
				exclusive := "exclusiveMinimum"
				if key == "maximum" {
					exclusive = "exclusiveMaximum"
				}
				if flag := node.member(exclusive); flag != nil && bytes.Equal(bytes.TrimSpace(raw[flag.value.start:flag.value.end]), []byte("true")) {
					key = exclusive
				}
			}
			return isVacuousBound(key, value)
		})...)
	}
	return document.apply(edits), len(edits) > 0, nil
}

func isVacuousBound(key string, member json.RawMessage) bool {
	decoder := json.NewDecoder(bytes.NewReader(member))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	number, ok := token.(json.Number)
	if !ok {
		return false
	}
	parsed, err := strconv.ParseFloat(number.String(), 64)
	if err != nil && !math.IsInf(parsed, 0) {
		return false
	}
	switch key {
	case "minimum":
		return parsed <= -math.MaxFloat64
	case "maximum":
		return parsed >= math.MaxFloat64
	case "exclusiveMinimum":
		return parsed < -math.MaxFloat64
	case "exclusiveMaximum":
		return parsed > math.MaxFloat64
	default:
		return false
	}
}
