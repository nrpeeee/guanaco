package main

import (
	"strings"
	"testing"
)

func TestExtractTextEdgeCases(t *testing.T) {
	long := strings.Repeat("é", 20) + " " + strings.Repeat("ü", 15) // 36 runes, 71 bytes
	got := extractText(`<html><body><p>` + long + `</p></body></html>`)
	if !strings.Contains(got, "éé") {
		t.Fatalf("a 36-rune line was dropped: %q", got)
	}
	// '>' inside a quoted attribute must not end the tag early.
	got = extractText(`<p><a title="a > b" href="x">` + strings.Repeat("visible text ", 5) + `</a></p>`)
	if strings.Contains(got, "b\"") || strings.Contains(got, "href") || !strings.Contains(got, "visible text") {
		t.Fatalf("attribute leaked into text: %q", got)
	}
	got = extractText(`<script>var x = "keep out";</script><p>` + strings.Repeat("body words ", 6) + `</p>`)
	if strings.Contains(got, "keep out") {
		t.Fatalf("script content leaked: %q", got)
	}
}

func TestParseDDGAttributeOrderAndPairing(t *testing.T) {
	page := `<div class="result"><a href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fa.example%2F1" class="result__a" rel="x">First &amp; one</a>
<a class="result__snippet" href="#">Snippet <b>one</b></a></div>
<div><a rel="x" class='result__a' href="https://b.example/2">Second</a></div>`
	res := parseDDG(page, "result__a", "result__snippet", 5)
	if len(res) != 2 {
		t.Fatalf("got %d results: %+v", len(res), res)
	}
	if res[0].URL != "https://a.example/1" || res[0].Title != "First & one" || !strings.Contains(res[0].Snippet, "Snippet one") {
		t.Errorf("first result wrong: %+v", res[0])
	}
	if res[1].URL != "https://b.example/2" || res[1].Snippet != "" {
		t.Errorf("second result wrong: %+v", res[1])
	}
}
