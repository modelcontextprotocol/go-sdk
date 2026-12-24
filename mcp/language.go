// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"regexp"
	"strconv"
	"strings"
)

const (
	// MetaKeyAcceptLanguage carries the per-request natural-language preference
	// as an HTTP Accept-Language field value.
	//
	// Experimental: this API implements draft SEP-2792 and may change.
	MetaKeyAcceptLanguage = "io.modelcontextprotocol/acceptLanguage"

	// MetaKeyContentLanguage reports the actual language of a result,
	// notification, or localized error data as an HTTP Content-Language value.
	//
	// Experimental: this API implements draft SEP-2792 and may change.
	MetaKeyContentLanguage = "io.modelcontextprotocol/contentLanguage"
)

// AcceptLanguage returns the valid language preference in req's metadata, or
// the empty string if it is absent or malformed. It does not consult headers
// or preferences from earlier requests.
//
// Experimental: this API implements draft SEP-2792 and may change.
func AcceptLanguage(req Request) string {
	if req != nil && HasParams(req) {
		value, _ := req.GetParams().GetMeta()[MetaKeyAcceptLanguage].(string)
		if parseAcceptLanguage(value) != nil {
			return value
		}
	}
	return ""
}

// SetContentLanguage reports the language actually used in a result or
// notification without changing its other metadata. language must be a valid
// Content-Language field value.
//
// Experimental: this API implements draft SEP-2792 and may change.
func SetContentLanguage(value interface {
	GetMeta() map[string]any
	SetMeta(map[string]any)
}, language string) {
	meta := value.GetMeta()
	if meta == nil {
		meta = make(map[string]any)
		value.SetMeta(meta)
	}
	meta[MetaKeyContentLanguage] = language
}

// ContentLanguage returns the language reported in value's metadata, or the
// empty string if it is absent or is not a well-formed list of BCP 47 language
// tags. A malformed report does not identify a language.
//
// Experimental: this API implements draft SEP-2792 and may change.
func ContentLanguage(value interface{ GetMeta() map[string]any }) string {
	language, _ := value.GetMeta()[MetaKeyContentLanguage].(string)
	if language == "" {
		return ""
	}
	for tag := range strings.SplitSeq(language, ",") {
		if !languageTag.MatchString(strings.Trim(tag, " \t")) {
			return ""
		}
	}
	return language
}

// languageTag approximates the BCP 47 well-formedness grammar: a primary
// language or private-use or grandfathered prefix, then alphanumeric subtags.
var languageTag = regexp.MustCompile(`^(?:[A-Za-z]{2,8}(?:-[A-Za-z0-9]{1,8})*|[xXiI](?:-[A-Za-z0-9]{1,8})+)$`)

// NegotiateLanguage selects a supported language using weighted, case-insensitive
// language lookup. It returns defaultLanguage when preference is absent,
// malformed, or has no supported match. For equally preferred languages, it
// uses the order of the ranges, then match specificity, the default language,
// and supported order.
//
// Experimental: this API implements draft SEP-2792 and may change.
func NegotiateLanguage(preference string, supported []string, defaultLanguage string) string {
	ranges := parseAcceptLanguage(preference)
	if len(ranges) == 0 {
		return defaultLanguage
	}
	best, bestQuality, bestPosition, bestSpecificity := defaultLanguage, 0, len(ranges), -1
	for _, language := range supported {
		tag := strings.ToLower(language)
		selected, quality, specificity, direct := len(ranges), 0, -1, false
		for i, r := range ranges {
			n, exactRange := languageSpecificity(r.tag, tag, r.quality > 0)
			if n < 0 || (direct && !exactRange) {
				continue
			}
			if n > specificity || (exactRange && !direct) || (n == specificity && r.quality > quality) {
				selected, quality, specificity, direct = i, r.quality, n, exactRange
			}
		}
		if quality == 0 {
			continue
		}
		if quality > bestQuality || (quality == bestQuality && (selected < bestPosition ||
			(selected == bestPosition && (specificity > bestSpecificity ||
				specificity == bestSpecificity && strings.EqualFold(language, defaultLanguage))))) {
			best, bestQuality, bestPosition, bestSpecificity = language, quality, selected, specificity
		}
	}
	return best
}

// languageSpecificity distinguishes an explicit range match from a fallback
// obtained by truncating a range. Wildcards are less specific than either.
func languageSpecificity(languageRange, tag string, allowFallback bool) (int, bool) {
	if languageRange == "*" {
		return 0, false
	}
	direct := true
	for languageRange != "" {
		if tag == languageRange {
			return 2*len(languageRange) + 1, direct
		}
		if strings.HasPrefix(tag, languageRange+"-") {
			return 2 * len(languageRange), direct
		}
		if !allowFallback {
			break
		}
		direct = false
		last := strings.LastIndexByte(languageRange, '-')
		if last < 0 {
			break
		}
		languageRange = languageRange[:last]
		if last = strings.LastIndexByte(languageRange, '-'); last >= 0 && len(languageRange)-last == 2 {
			languageRange = languageRange[:last]
		}
	}
	return -1, false
}

type languageRange struct {
	tag     string
	quality int
}

var acceptLanguageRange = regexp.MustCompile(`^(\*|[A-Za-z]{1,8}(?:-[A-Za-z0-9]{1,8})*)(?:[ \t]*;[ \t]*[qQ]=([01])(?:\.([0-9]{0,3}))?)?$`)

func parseAcceptLanguage(value string) []languageRange {
	var ranges []languageRange
	for item := range strings.SplitSeq(value, ",") {
		item = strings.Trim(item, " \t")
		if item == "" {
			continue
		}
		match := acceptLanguageRange.FindStringSubmatch(item)
		if match == nil {
			return nil
		}
		fraction, _ := strconv.Atoi((match[3] + "000")[:3])
		q := 1000
		if match[2] == "0" {
			q = fraction
		} else if fraction != 0 {
			return nil
		}
		ranges = append(ranges, languageRange{strings.ToLower(match[1]), q})
	}
	return ranges
}
