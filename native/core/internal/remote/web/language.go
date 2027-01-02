package web

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// Of what a browser says of its user's languages, this much is read.
	mostLanguage  = 512
	mostLanguages = 32
)

var weight = regexp.MustCompile(`^(?:0(?:\.\d+)?|1(?:\.0+)?)$`)

// language is the one of the app's that the user of a browser reads best, by its Accept-Language.
func language(header string) string {
	type wish struct {
		tag    string
		weight float64
	}
	var wishes []wish
	parts := strings.Split(header[:min(len(header), mostLanguage)], ",")
	for _, part := range parts[:min(len(parts), mostLanguages)] {
		tag, rest, _ := strings.Cut(part, ";")
		w := wish{strings.TrimSpace(tag), 1}
		for param := range strings.SplitSeq(rest, ";") {
			if name, value, ok := strings.Cut(strings.TrimSpace(param), "="); ok && strings.EqualFold(name, "q") {
				if value = strings.TrimSpace(value); weight.MatchString(value) {
					w.weight, _ = strconv.ParseFloat(value, 64)
				}
				break
			}
		}
		if w.tag != "" && w.weight > 0 {
			wishes = append(wishes, w)
		}
	}
	slices.SortStableFunc(wishes, func(a, b wish) int { return cmp.Compare(b.weight, a.weight) })
	for _, w := range wishes {
		if known := known(w.tag); known != "" {
			return known
		}
	}
	return "en"
}

// traditional are the regions whose Chinese is written in traditional characters.
var traditional = strings.Fields("AU BN GB GF HK ID MO PA PF PH SR TH TW US VN")

// known is the language of the app that a tag means, or "".
func known(tag string) string {
	parts := strings.Split(strings.ToLower(tag), "-")
	switch parts[0] {
	case "*", "en":
		return "en"
	case "zh":
		for _, part := range parts[1:] {
			switch {
			case part == "hans":
				return "zh-CN"
			case part == "hant", slices.Contains(traditional, strings.ToUpper(part)):
				return ""
			}
		}
		return "zh-CN"
	}
	return ""
}
