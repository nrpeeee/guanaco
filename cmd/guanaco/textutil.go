package main

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Cutting text to a size without leaving half a UTF-8 character behind, which
// would show up as a replacement character in error messages and prompts.

// truncateRunes cuts s to n characters and marks the cut with "…".
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// cutUTF8 returns at most the first n bytes of s.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// cutUTF8Suffix returns at most the last n bytes of s.
func cutUTF8Suffix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// trimPartialRune drops an incomplete character from the end of s, left there
// when the rest of the text was never captured.
func trimPartialRune(s string) string {
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			break
		}
	}
	return s
}

// Turning HTML into readable text, independent of any search engine.

var (
	// A tag: "<" + a name start, then anything up to ">" except that quoted
	// attribute values may themselves contain ">" (alt="a > b"). A lone "<" in
	// text ("1 < 2") is not a tag.
	tagRe   = regexp.MustCompile(`(?s)</?[A-Za-z!?](?:[^>"']|"[^"]*"|'[^']*')*>`)
	spaceRe = regexp.MustCompile(`[ \t\r\f\v]+`)
	wsRe    = regexp.MustCompile(`\s+`)
	nlRe    = regexp.MustCompile(`\n\s*\n+`)
)

func cleanText(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
}

var stripBlocks = func() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, t := range []string{"script", "style", "noscript", "svg", "head", "nav", "footer", "header", "form", "aside", "iframe", "template"} {
		out = append(out, regexp.MustCompile(`(?is)<`+t+`\b[^>]*>.*?</`+t+`\s*>`))
	}
	out = append(out, regexp.MustCompile(`(?s)<!--.*?-->`))
	return out
}()

var (
	articleRe = regexp.MustCompile(`(?is)<article\b[^>]*>(.*?)</article\s*>`)
	mainElRe  = regexp.MustCompile(`(?is)<main\b[^>]*>(.*?)</main\s*>`)
	blockTags = regexp.MustCompile(`(?is)<(/?(p|div|br|li|h[1-6]|tr|section|pre|blockquote|table|ul|ol)\b)(?:[^>"']|"[^"]*"|'[^']*')*>`)
)

// largestRegion returns the longest <main> or <article> body, or "".
func largestRegion(page string) string {
	best := ""
	for _, re := range []*regexp.Regexp{mainElRe, articleRe} {
		for _, m := range re.FindAllStringSubmatch(page, -1) {
			if len(m[1]) > len(best) {
				best = m[1]
			}
		}
	}
	return best
}

// extractText is a dependency-free "readability-lite": drop chrome, prefer
// <article>/<main>, keep paragraph breaks.
func extractText(page string) string {
	for _, re := range stripBlocks {
		page = re.ReplaceAllString(page, " ")
	}
	if best := largestRegion(page); len(best) > 500 {
		page = best
	}
	page = blockTags.ReplaceAllString(page, "\n")
	page = tagRe.ReplaceAllString(page, " ")
	page = html.UnescapeString(page)
	page = spaceRe.ReplaceAllString(page, " ")
	lines := strings.Split(page, "\n")
	var keep []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		// Count characters, not bytes: 30 bytes is ten CJK characters but only
		// thirty ASCII ones.
		last, _ := utf8.DecodeLastRuneInString(l)
		if utf8.RuneCountInString(l) >= 30 || (l != "" && strings.ContainsRune(".:!?。！？：", last)) {
			keep = append(keep, l)
		}
	}
	return strings.TrimSpace(nlRe.ReplaceAllString(strings.Join(keep, "\n"), "\n"))
}
