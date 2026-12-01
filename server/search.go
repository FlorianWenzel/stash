package main

// Turning what somebody typed into what the database is asked.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxTerms      = 8
	maxTermLength = 40
)

// searchTerms gives the words of a query: lower case, letters and digits
// only, each once, in the order typed.
func searchTerms(query string) []string {
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	terms := []string{}
	for _, word := range words {
		word = clip(word, maxTermLength)
		if !slices.Contains(terms, word) && len(terms) < maxTerms {
			terms = append(terms, word)
		}
	}
	return terms
}

// prefixQuery writes the words as a full-text query in which any of them
// may match and each also matches as the beginning of a longer word
// ("schrumpf" finds "schrumpfschlauch"). A single letter matches only
// itself, or it would find half the inventory.
func prefixQuery(terms []string) string {
	parts := make([]string, len(terms))
	for i, term := range terms {
		parts[i] = "'" + term + "'"
		if utf8.RuneCountInString(term) > 1 {
			parts[i] += ":*"
		}
	}
	return strings.Join(parts, " | ")
}

// clip cuts a text to at most n characters, never through the middle of one.
func clip(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	return string([]rune(text)[:n])
}
