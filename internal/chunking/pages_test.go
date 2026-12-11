package chunking_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
)

// sentencePage returns n words with a sentence end every ten words, so Split can
// cut a long paragraph at the target size.
func sentencePage(prefix string, n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("%s%d", prefix, i)
		if (i+1)%10 == 0 {
			words[i] += "."
		}
	}
	return strings.Join(words, " ")
}

// joinPages builds the text the way the extractor does: the pages joined by "\n".
func joinPages(pages []chunking.Page) string {
	texts := make([]string, len(pages))
	for i, p := range pages {
		texts[i] = p.Text
	}
	return strings.Join(texts, "\n")
}

type span struct{ from, to int }

func spans(chunks []chunking.Chunk) []span {
	out := make([]span, len(chunks))
	for i, c := range chunks {
		out[i] = span{c.PageFrom, c.PageTo}
	}
	return out
}

func equalSpans(a, b []span) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func splitPagesOK(t *testing.T, pages []chunking.Page) []chunking.Chunk {
	t.Helper()
	chunks, err := chunking.SplitPages(joinPages(pages), pages, chunking.DefaultConfig())
	if err != nil {
		t.Fatalf("SplitPages: %v", err)
	}
	return chunks
}

// TestSplit_KeepsEveryWordInOrder_RealPDFs proves on the seven harness PDFs what
// SplitPages relies on: the words of Split's chunks, in order, are the words of the
// document (none lost, none repeated), and SplitPages returns the same chunks.
func TestSplit_KeepsEveryWordInOrder_RealPDFs(t *testing.T) {
	cfg := productionChunkConfig(t)
	paths, err := filepath.Glob(filepath.Join(materialDir, "*.pdf"))
	if err != nil || len(paths) != 7 {
		t.Fatalf("se esperaban los 7 PDF de %s: %d, %v", materialDir, len(paths), err)
	}
	sort.Strings(paths)
	extractor := newGoldenExtractor(t)

	for _, p := range paths {
		t.Run(filepath.Base(p), func(t *testing.T) {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("leyendo %s: %v", p, err)
			}
			res, err := extractor.ExtractWithMetadata(context.Background(), bytes.NewReader(raw), pdf.PageRange{})
			if err != nil {
				t.Fatalf("extrayendo %s: %v", p, err)
			}

			plain := chunking.Split(res.Text, cfg)
			var chunkWords []string
			for _, c := range plain {
				chunkWords = append(chunkWords, strings.Fields(c.Text)...)
			}
			docWords := strings.Fields(res.Text)
			if strings.Join(chunkWords, "\x00") != strings.Join(docWords, "\x00") {
				t.Fatalf("las palabras de los trozos (%d) no son, en orden, las del documento (%d)", len(chunkWords), len(docWords))
			}

			paged, err := chunking.SplitPages(res.Text, toChunkPages(res.Pages), cfg)
			if err != nil {
				t.Fatalf("SplitPages: %v", err)
			}
			if len(paged) != len(plain) {
				t.Fatalf("SplitPages dio %d trozos, Split %d", len(paged), len(plain))
			}
			prevTo := 1
			for i, c := range paged {
				if c.Seq != plain[i].Seq || c.Text != plain[i].Text {
					t.Fatalf("trozo %d: SplitPages cambió el trozo de Split", i)
				}
				if c.PageFrom < prevTo || c.PageTo < c.PageFrom || c.PageTo > res.PageCount {
					t.Fatalf("trozo %d: páginas %d..%d fuera de orden (anterior hasta %d, total %d)", i, c.PageFrom, c.PageTo, prevTo, res.PageCount)
				}
				prevTo = c.PageTo
			}
			if last := paged[len(paged)-1]; res.PageCount == 6 && last.PageTo != 6 {
				t.Fatalf("el último trozo del PDF de seis páginas termina en la %d", last.PageTo)
			}
		})
	}
}

func TestSplitPages_ChunkAcrossTwoPages(t *testing.T) {
	pages := []chunking.Page{
		{Number: 1, Text: sentencePage("a", 200)},
		{Number: 2, Text: sentencePage("b", 200)},
		{Number: 3, Text: sentencePage("c", 200)},
	}
	got := spans(splitPagesOK(t, pages))
	want := []span{{1, 2}, {2, 3}}
	if !equalSpans(got, want) {
		t.Fatalf("páginas por trozo = %v, quiero %v", got, want)
	}
}

func TestSplitPages_RangeKeepsRealPageNumbers(t *testing.T) {
	pages := []chunking.Page{
		{Number: 3, Text: sentencePage("a", 200)},
		{Number: 4, Text: sentencePage("b", 200)},
		{Number: 5, Text: sentencePage("c", 200)},
	}
	got := spans(splitPagesOK(t, pages))
	want := []span{{3, 4}, {4, 5}}
	if !equalSpans(got, want) {
		t.Fatalf("con el rango 3 a 5, páginas por trozo = %v, quiero %v (no 1, 2 y 3)", got, want)
	}
}

func TestSplitPages_EmptyPageDoesNotShiftNumbering(t *testing.T) {
	t.Run("un trozo que la salta", func(t *testing.T) {
		pages := []chunking.Page{
			{Number: 1, Text: sentencePage("a", 150)},
			{Number: 2, Text: ""},
			{Number: 3, Text: sentencePage("c", 150)},
		}
		got := spans(splitPagesOK(t, pages))
		if want := []span{{1, 3}}; !equalSpans(got, want) {
			t.Fatalf("páginas por trozo = %v, quiero %v", got, want)
		}
	})

	t.Run("un trozo a cada lado", func(t *testing.T) {
		pages := []chunking.Page{
			{Number: 1, Text: sentencePage("a", 300)},
			{Number: 2, Text: ""},
			{Number: 3, Text: sentencePage("c", 300)},
		}
		got := spans(splitPagesOK(t, pages))
		if want := []span{{1, 1}, {3, 3}}; !equalSpans(got, want) {
			t.Fatalf("páginas por trozo = %v, quiero %v", got, want)
		}
	})
}

func TestSplitPages_SameChunksAsSplit(t *testing.T) {
	pages := []chunking.Page{
		{Number: 1, Text: sentencePage("a", 120)},
		{Number: 2, Text: sentencePage("b", 380)},
	}
	text := joinPages(pages)
	paged, err := chunking.SplitPages(text, pages, chunking.DefaultConfig())
	if err != nil {
		t.Fatalf("SplitPages: %v", err)
	}
	plain := chunking.Split(text, chunking.DefaultConfig())
	if len(paged) != len(plain) {
		t.Fatalf("SplitPages dio %d trozos, Split %d", len(paged), len(plain))
	}
	for i := range plain {
		if plain[i].PageFrom != 0 || plain[i].PageTo != 0 {
			t.Fatalf("Split no rellena páginas: %+v", plain[i])
		}
		if paged[i].Seq != plain[i].Seq || paged[i].Text != plain[i].Text {
			t.Fatalf("trozo %d distinto de Split", i)
		}
	}
}

func TestSplitPages_EmptyText(t *testing.T) {
	chunks, err := chunking.SplitPages("   \n ", []chunking.Page{{Number: 1, Text: ""}}, chunking.DefaultConfig())
	if err != nil || len(chunks) != 0 {
		t.Fatalf("texto vacío: %d trozos, %v", len(chunks), err)
	}
}

func TestSplitPages_MismatchIsAnError(t *testing.T) {
	text := sentencePage("a", 50)
	words := strings.Fields(text)
	cases := map[string][]chunking.Page{
		"faltan palabras":    {{Number: 1, Text: sentencePage("a", 40)}},
		"sobran palabras":    {{Number: 1, Text: sentencePage("a", 60)}},
		"palabras distintas": {{Number: 1, Text: sentencePage("b", 50)}},
		"sin páginas":        nil,
		"orden cambiado":     {{Number: 1, Text: strings.Join(reversed(words), " ")}},
		"páginas cruzadas": {
			{Number: 1, Text: strings.Join(words[25:], " ")},
			{Number: 2, Text: strings.Join(words[:25], " ")},
		},
	}
	for name, pages := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := chunking.SplitPages(text, pages, chunking.DefaultConfig())
			if !errors.Is(err, chunking.ErrPagesMismatch) {
				t.Fatalf("se esperaba ErrPagesMismatch, salió %v", err)
			}
		})
	}
}

func reversed(in []string) []string {
	out := make([]string, len(in))
	for i, w := range in {
		out[len(in)-1-i] = w
	}
	return out
}

// toChunkPages converts the extractor's pages into the chunker's.
func toChunkPages(pages []pdf.Page) []chunking.Page {
	out := make([]chunking.Page, len(pages))
	for i, p := range pages {
		out[i] = chunking.Page{Number: p.Number, Text: p.Text}
	}
	return out
}
