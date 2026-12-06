package main

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const tagsHelp = "Укажите от 1 до 8 тегов через пробел. Каждый тег начинается с # и содержит до 32 букв, цифр или знаков подчёркивания."

var tagPattern = regexp.MustCompile(`^[\p{L}\p{M}\p{Nd}_]+$`)

type postTag struct {
	Label string
	Key   string
}

func parseTag(label string) (postTag, bool) {
	value, present := strings.CutPrefix(label, "#")
	if !present {
		return postTag{}, false
	}
	value = norm.NFC.String(value)
	if !validText(value, 1, 32) || !tagPattern.MatchString(value) ||
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
		return postTag{}, false
	}
	key := norm.NFC.String(cases.Fold().String(value))
	switch key {
	case "zenit", "фкзенит", "fczenit", "фк_зенит", "fc_zenit":
		key = "зенит"
	}
	return postTag{Label: "#" + value, Key: key}, true
}

func parsePostTags(input string) ([]postTag, error) {
	labels := strings.Fields(input)
	if len(labels) == 0 || len(labels) > 8 {
		return nil, errors.New(tagsHelp)
	}
	tags := make([]postTag, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		tag, ok := parseTag(label)
		if !ok {
			return nil, errors.New(tagsHelp)
		}
		if !seen[tag.Key] {
			tags = append(tags, tag)
			seen[tag.Key] = true
		}
	}
	return tags, nil
}
