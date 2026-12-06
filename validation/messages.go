package validation

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

func (r *run) message(field Field, failure *Failure) string {
	text := cmp.Or(failure.Message, defaultMessage(failure.Rule, field.Kind()))
	if strings.IndexByte(text, ':') < 0 {
		return text
	}

	label := field.Label()
	indexVal, posVal, hasPos := field.positionValues()

	return replaceMessage(text, label, true, indexVal, posVal, hasPos, failure.Replace)
}

// replaceMessage fills in each :name placeholder in text with the matching
// replacement, giving failure.Replace priority over built-in placeholders
// (:attribute, :Attribute, :ATTRIBUTE, :index, :position). Longest placeholder
// match wins at each ':', and replacement values are never re-scanned.
func replaceMessage(text, label string, hasLabel bool, indexVal, posVal string, hasPos bool, extra map[string]string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(text); {
		colon := strings.IndexByte(text[i:], ':')
		if colon < 0 {
			break
		}
		pos := i + colon
		rest := text[pos+1:]
		bestLen := -1
		var bestVal string

		// Check built-in placeholders first; extra overrides on equal length.
		if hasLabel {
			if strings.HasPrefix(rest, "attribute") {
				bestLen = 9
				bestVal = label
			} else if strings.HasPrefix(rest, "Attribute") {
				bestLen = 9
				bestVal = upperFirst(label)
			} else if strings.HasPrefix(rest, "ATTRIBUTE") {
				bestLen = 9
				bestVal = strings.ToUpper(label)
			}
		}
		if hasPos && bestLen < 8 {
			if strings.HasPrefix(rest, "position") {
				bestLen = 8
				bestVal = posVal
			} else if bestLen < 5 && strings.HasPrefix(rest, "index") {
				bestLen = 5
				bestVal = indexVal
			}
		}

		for name, val := range extra {
			if len(name) >= bestLen && strings.HasPrefix(rest, name) {
				bestLen = len(name)
				bestVal = val
			}
		}

		if bestLen >= 0 {
			if b.Len() == 0 {
				b.Grow(len(text) + 32)
			}
			b.WriteString(text[last:pos])
			b.WriteString(bestVal)
			i = pos + 1 + bestLen
			last = i
		} else {
			i = pos + 1
		}
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])

	return b.String()
}

func (f Field) positionValues() (indexVal, posVal string, ok bool) {
	for _, star := range f.stars {
		if index, err := strconv.Atoi(star); err == nil {
			return star, strconv.Itoa(index + 1), true
		}
	}

	return "", "", false
}

func defaultMessage(rule string, kind Kind) string {
	if text, ok := messages[rule+"."+kind.messageKey()]; ok {
		return text
	}
	if text, ok := messages[rule]; ok {
		return text
	}

	return "The :attribute field is invalid."
}

func upperFirst(text string) string {
	for i := range text {
		if i > 0 {
			return strings.ToUpper(text[:i]) + text[i:]
		}
	}

	return strings.ToUpper(text)
}

func (r *run) labelOf(path string, segments []string) string {
	if text, ok := scopedTextAt(r.labels, segments); ok {
		return text
	}

	return defaultLabel(path, segments)
}

func scopedTextAt(entries []scopedText, segments []string) (string, bool) {
	for _, entry := range entries {
		if matchesScopedPattern(entry.base, entry.pattern, segments) {
			return entry.text, true
		}
	}

	return "", false
}

// matchesScopedPattern reports whether concrete path segments match a rule's
// concrete base followed by its dot-separated pattern (where "*" matches any
// single segment).
func matchesScopedPattern(base []string, pattern string, segments []string) bool {
	var patSegs []string
	if pattern != "" {
		patSegs = strings.Split(pattern, ".")
	}
	if len(base)+len(patSegs) != len(segments) {
		return false
	}
	for i, b := range base {
		if b != segments[i] {
			return false
		}
	}
	for i, p := range patSegs {
		if p != "*" && p != segments[len(base)+i] {
			return false
		}
	}

	return true
}

// defaultLabel returns the field's path in lowercase words, so last_name and
// lastName read "last name". A path into a list, such as items.2.quantity,
// stays as it is, as in Laravel.
func defaultLabel(path string, segments []string) string {
	if slices.ContainsFunc(segments, isIndex) {
		return path
	}

	var label strings.Builder
	for i, r := range path {
		if i > 0 && 'A' <= r && r <= 'Z' {
			label.WriteByte(' ')
		}
		if r == '_' {
			r = ' '
		}
		label.WriteRune(r)
	}

	return strings.ToLower(label.String())
}

func isIndex(segment string) bool {
	if len(segment) == 0 || len(segment) > 20 {
		return false
	}
	for i := range len(segment) {
		if segment[i] < '0' || segment[i] > '9' {
			return false
		}
	}
	if len(segment) < 20 {
		return true
	}
	_, err := strconv.ParseUint(segment, 10, 64)

	return err == nil
}

// messages holds the default English validation messages keyed by rule name.
// Size rules define one message per field kind, such as "max.string".
var messages = map[string]string{
	"accepted":               "The :attribute field must be accepted.",
	"accepted_if":            "The :attribute field must be accepted when :other is :value.",
	"active_url":             "The :attribute field must be a valid URL.",
	"after":                  "The :attribute field must be a date after :date.",
	"after_or_equal":         "The :attribute field must be a date after or equal to :date.",
	"after_today":            "The :attribute field must be a date after today.",
	"alpha":                  "The :attribute field must only contain letters.",
	"alpha_dash":             "The :attribute field must only contain letters, numbers, dashes, and underscores.",
	"allowed_keys":           "The :attribute field must only contain the following keys: :values.",
	"alpha_num":              "The :attribute field must only contain letters and numbers.",
	"any_of":                 "The :attribute field is invalid.",
	"array":                  "The :attribute field must be an array.",
	"ascii":                  "The :attribute field must only contain single-byte alphanumeric characters and symbols.",
	"base64":                 "The :attribute field must be a valid Base64 string.",
	"before":                 "The :attribute field must be a date before :date.",
	"before_or_equal":        "The :attribute field must be a date before or equal to :date.",
	"before_today":           "The :attribute field must be a date before today.",
	"between.array":          "The :attribute field must have between :min and :max items.",
	"between.file":           "The :attribute field must be between :min and :max kilobytes.",
	"between.numeric":        "The :attribute field must be between :min and :max.",
	"between.string":         "The :attribute field must be between :min and :max characters.",
	"boolean":                "The :attribute field must be true or false.",
	"can":                    "The :attribute field contains an unauthorized value.",
	"confirmed":              "The :attribute field confirmation does not match.",
	"contains":               "The :attribute field is missing a required value.",
	"current_password":       "The password is incorrect.",
	"date":                   "The :attribute field must be a valid date.",
	"date_equals":            "The :attribute field must be a date equal to :date.",
	"date_format":            "The :attribute field must match the format :format.",
	"decimal":                "The :attribute field must have :decimal decimal places.",
	"declined":               "The :attribute field must be declined.",
	"declined_if":            "The :attribute field must be declined when :other is :value.",
	"different":              "The :attribute field and :other must be different.",
	"digits":                 "The :attribute field must be :digits digits.",
	"digits_between":         "The :attribute field must be between :min and :max digits.",
	"dimensions":             "The :attribute field has invalid image dimensions.",
	"distinct":               "The :attribute field has a duplicate value.",
	"doesnt_contain":         "The :attribute field must not contain any of the following: :values.",
	"doesnt_end_with":        "The :attribute field must not end with one of the following: :values.",
	"doesnt_start_with":      "The :attribute field must not start with one of the following: :values.",
	"email":                  "The :attribute field must be a valid email address.",
	"encoding":               "The :attribute field must be encoded in :encoding.",
	"ends_with":              "The :attribute field must end with one of the following: :values.",
	"enum":                   "The selected :attribute is invalid.",
	"exists":                 "The selected :attribute is invalid.",
	"extensions":             "The :attribute field must have one of the following extensions: :values.",
	"file":                   "The :attribute field must be a file.",
	"filled":                 "The :attribute field must have a value.",
	"gt.array":               "The :attribute field must have more than :value items.",
	"gt.file":                "The :attribute field must be greater than :value kilobytes.",
	"gt.numeric":             "The :attribute field must be greater than :value.",
	"gt.string":              "The :attribute field must be greater than :value characters.",
	"gte.array":              "The :attribute field must have :value items or more.",
	"gte.file":               "The :attribute field must be greater than or equal to :value kilobytes.",
	"gte.numeric":            "The :attribute field must be greater than or equal to :value.",
	"gte.string":             "The :attribute field must be greater than or equal to :value characters.",
	"hex_color":              "The :attribute field must be a valid hexadecimal color.",
	"image":                  "The :attribute field must be an image.",
	"in":                     "The selected :attribute is invalid.",
	"in_array":               "The :attribute field must exist in :other.",
	"in_array_keys":          "The :attribute field must contain at least one of the following keys: :values.",
	"integer":                "The :attribute field must be an integer.",
	"ip":                     "The :attribute field must be a valid IP address.",
	"ipv4":                   "The :attribute field must be a valid IPv4 address.",
	"ipv6":                   "The :attribute field must be a valid IPv6 address.",
	"json":                   "The :attribute field must be a valid JSON string.",
	"list":                   "The :attribute field must be a list.",
	"lowercase":              "The :attribute field must be lowercase.",
	"lt.array":               "The :attribute field must have less than :value items.",
	"lt.file":                "The :attribute field must be less than :value kilobytes.",
	"lt.numeric":             "The :attribute field must be less than :value.",
	"lt.string":              "The :attribute field must be less than :value characters.",
	"lte.array":              "The :attribute field must not have more than :value items.",
	"lte.file":               "The :attribute field must be less than or equal to :value kilobytes.",
	"lte.numeric":            "The :attribute field must be less than or equal to :value.",
	"lte.string":             "The :attribute field must be less than or equal to :value characters.",
	"mac_address":            "The :attribute field must be a valid MAC address.",
	"max.array":              "The :attribute field must not have more than :max items.",
	"max.file":               "The :attribute field must not be greater than :max kilobytes.",
	"max.numeric":            "The :attribute field must not be greater than :max.",
	"max.string":             "The :attribute field must not be greater than :max characters.",
	"max_digits":             "The :attribute field must not have more than :max digits.",
	"mimes":                  "The :attribute field must be a file of type: :values.",
	"min.array":              "The :attribute field must have at least :min items.",
	"min.file":               "The :attribute field must be at least :min kilobytes.",
	"min.numeric":            "The :attribute field must be at least :min.",
	"min.string":             "The :attribute field must be at least :min characters.",
	"min_digits":             "The :attribute field must have at least :min digits.",
	"missing":                "The :attribute field must be missing.",
	"missing_if":             "The :attribute field must be missing when :other is :value.",
	"missing_unless":         "The :attribute field must be missing unless :other is :value.",
	"missing_with":           "The :attribute field must be missing when :values is present.",
	"missing_with_all":       "The :attribute field must be missing when :values are present.",
	"multiple_of":            "The :attribute field must be a multiple of :value.",
	"not_in":                 "The selected :attribute is invalid.",
	"not_regex":              "The :attribute field format is invalid.",
	"numeric":                "The :attribute field must be a number.",
	"password.letters":       "The :attribute field must contain at least one letter.",
	"password.mixed":         "The :attribute field must contain at least one uppercase and one lowercase letter.",
	"password.numbers":       "The :attribute field must contain at least one number.",
	"password.symbols":       "The :attribute field must contain at least one symbol.",
	"password.uncompromised": "The given :attribute has appeared in a data leak. Please choose a different :attribute.",
	"present":                "The :attribute field must be present.",
	"present_if":             "The :attribute field must be present when :other is :value.",
	"present_unless":         "The :attribute field must be present unless :other is :value.",
	"present_with":           "The :attribute field must be present when :values is present.",
	"present_with_all":       "The :attribute field must be present when :values are present.",
	"prohibited":             "The :attribute field is prohibited.",
	"prohibited_if":          "The :attribute field is prohibited when :other is :value.",
	"prohibited_if_accepted": "The :attribute field is prohibited when :other is accepted.",
	"prohibited_if_declined": "The :attribute field is prohibited when :other is declined.",
	"prohibited_unless":      "The :attribute field is prohibited unless :other is in :values.",
	"prohibits":              "The :attribute field prohibits :other from being present.",
	"regex":                  "The :attribute field format is invalid.",
	"required":               "The :attribute field is required.",
	"required_if":            "The :attribute field is required when :other is :value.",
	"required_if_accepted":   "The :attribute field is required when :other is accepted.",
	"required_if_declined":   "The :attribute field is required when :other is declined.",
	"required_unless":        "The :attribute field is required unless :other is in :values.",
	"required_with":          "The :attribute field is required when :values is present.",
	"required_with_all":      "The :attribute field is required when :values are present.",
	"required_without":       "The :attribute field is required when :values is not present.",
	"required_without_all":   "The :attribute field is required when none of :values are present.",
	"required_keys":          "The :attribute field must contain entries for: :values.",
	"same":                   "The :attribute field must match :other.",
	"size.array":             "The :attribute field must contain :size items.",
	"size.file":              "The :attribute field must be :size kilobytes.",
	"size.numeric":           "The :attribute field must be :size.",
	"size.string":            "The :attribute field must be :size characters.",
	"starts_with":            "The :attribute field must start with one of the following: :values.",
	"string":                 "The :attribute field must be a string.",
	"today_or_after":         "The :attribute field must be a date after or equal to today.",
	"today_or_before":        "The :attribute field must be a date before or equal to today.",
	"timezone":               "The :attribute field must be a valid timezone.",
	"unique":                 "The :attribute has already been taken.",
	"uploaded":               "The :attribute failed to upload.",
	"uppercase":              "The :attribute field must be uppercase.",
	"url":                    "The :attribute field must be a valid URL.",
	"ulid":                   "The :attribute field must be a valid ULID.",
	"uuid":                   "The :attribute field must be a valid UUID.",
}
