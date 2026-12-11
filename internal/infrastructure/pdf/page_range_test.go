package pdf

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sixPagePDF is the only multi-page PDF of the harness (independencia_hispanoamerica).
var sixPagePDF = filepath.Join("..", "..", "..", "cmd", "llm-harness", "testdata", "material", "independencia_hispanoamerica.pdf")

func readSixPagePDF(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(sixPagePDF)
	require.NoError(t, err)
	return data
}

func extractRange(t *testing.T, data []byte, r PageRange) (*ExtractionResult, error) {
	t.Helper()
	return newTestExtractor(t, testMaxBytes).ExtractWithMetadata(context.Background(), bytes.NewReader(data), r)
}

func pageNumbers(pages []Page) []int {
	out := make([]int, len(pages))
	for i, p := range pages {
		out[i] = p.Number
	}
	return out
}

func pageWords(pages []Page) []string {
	var out []string
	for _, p := range pages {
		out = append(out, strings.Fields(p.Text)...)
	}
	return out
}

// TestPageRange_PagesHaveTheWordsOfText proves, on every real PDF, that the cleaned
// text of each page, put in order, has exactly the words of Text.
func TestPageRange_PagesHaveTheWordsOfText(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.pdf"))
	require.NoError(t, err)
	paths = append(paths, sixPagePDF)
	require.Len(t, paths, 7)

	for _, p := range paths {
		t.Run(filepath.Base(p), func(t *testing.T) {
			data, err := os.ReadFile(p)
			require.NoError(t, err)
			res, err := extractRange(t, data, PageRange{})
			require.NoError(t, err)

			require.Len(t, res.Pages, res.PageCount)
			assert.Equal(t, strings.Fields(res.Text), pageWords(res.Pages))
			assert.Equal(t, res.WordCount, len(pageWords(res.Pages)))
		})
	}
}

func TestPageRange_SixPagePDF(t *testing.T) {
	data := readSixPagePDF(t)
	whole, err := extractRange(t, data, PageRange{})
	require.NoError(t, err)
	require.Equal(t, 6, whole.PageCount)
	require.Equal(t, []int{1, 2, 3, 4, 5, 6}, pageNumbers(whole.Pages))

	t.Run("2 a 3 devuelve esas dos páginas con su número", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 2, To: 3})
		require.NoError(t, err)
		assert.Equal(t, []int{2, 3}, pageNumbers(res.Pages))
		assert.Equal(t, whole.Pages[1:3], res.Pages, "cada página del rango es la misma que en el documento entero")
		assert.Equal(t, strings.Fields(res.Text), pageWords(res.Pages))
		assert.Equal(t, 6, res.PageCount, "PageCount sigue siendo el del documento")
	})

	t.Run("page_to 99 se recorta a 6", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 1, To: 99})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3, 4, 5, 6}, pageNumbers(res.Pages))
		assert.Equal(t, whole.Text, res.Text)
	})

	t.Run("1 a 6 da el mismo texto, byte a byte, que sin rango", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 1, To: 6})
		require.NoError(t, err)
		assert.Equal(t, whole.Text, res.Text)
		assert.Equal(t, whole.RawText, res.RawText)
		assert.Equal(t, whole.Pages, res.Pages)
	})

	t.Run("page_from 7 está fuera del documento", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 7})
		assert.ErrorIs(t, err, ErrPageRangeOutOfDocument)
		assert.Nil(t, res)

		_, err = extractRange(t, data, PageRange{From: 7, To: 9})
		assert.ErrorIs(t, err, ErrPageRangeOutOfDocument)
	})

	t.Run("solo page_from", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 5})
		require.NoError(t, err)
		assert.Equal(t, []int{5, 6}, pageNumbers(res.Pages))
		assert.Equal(t, whole.Pages[4:], res.Pages)
	})

	t.Run("solo page_to", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{To: 2})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2}, pageNumbers(res.Pages))
		assert.Equal(t, whole.Pages[:2], res.Pages)
	})
}

// textPage returns n distinct ASCII words; the generated PDFs only use WinAnsi.
func textPage(prefix string, n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return strings.Join(words, " ")
}

// buildTestPDF writes a valid PDF with one page per entry; "" is a page without text.
func buildTestPDF(t *testing.T, pages []string) []byte {
	t.Helper()
	n := len(pages)
	kids := make([]string, n)
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 4+2*i)
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	}
	for i, text := range pages {
		objs = append(objs, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 3 0 R >> >> /MediaBox [0 0 612 792] /Contents %d 0 R >>", 5+2*i))
		var stream strings.Builder
		if text != "" {
			stream.WriteString("BT\n/F1 10 Tf\n40 760 Td\n")
			words := strings.Fields(text)
			for len(words) > 0 {
				k := min(8, len(words))
				fmt.Fprintf(&stream, "(%s ) Tj\n0 -12 Td\n", strings.Join(words[:k], " "))
				words = words[k:]
			}
			stream.WriteString("ET")
		}
		objs = append(objs, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", stream.Len(), stream.String()))
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

func TestPageRange_WithoutText(t *testing.T) {
	data := buildTestPDF(t, []string{"", "", textPage("alfa", 60)})

	t.Run("la página con texto se lee: la prueba no es vacía", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 3, To: 3})
		require.NoError(t, err)
		require.Equal(t, []int{3}, pageNumbers(res.Pages))
		assert.Len(t, strings.Fields(res.Pages[0].Text), 60)
	})

	t.Run("un rango sin texto da su error y no «escaneado»", func(t *testing.T) {
		res, err := extractRange(t, data, PageRange{From: 1, To: 2})
		assert.ErrorIs(t, err, ErrPageRangeWithoutText)
		assert.NotErrorIs(t, err, ErrPDFScanned)
		assert.Nil(t, res)
	})

	t.Run("sin rango, un documento sin texto sigue siendo «escaneado»", func(t *testing.T) {
		empty := buildTestPDF(t, []string{"", ""})
		_, err := extractRange(t, empty, PageRange{})
		assert.ErrorIs(t, err, ErrPDFScanned)
		assert.NotErrorIs(t, err, ErrPageRangeWithoutText)
	})

	t.Run("un rango que cubre todo el documento falla como sin rango", func(t *testing.T) {
		empty := buildTestPDF(t, []string{"", ""})
		for _, r := range []PageRange{{From: 1, To: 2}, {From: 1, To: 99}, {From: 1}, {To: 2}} {
			_, err := extractRange(t, empty, r)
			assert.ErrorIs(t, err, ErrPDFScanned, "rango %+v", r)
			assert.NotErrorIs(t, err, ErrPageRangeWithoutText, "rango %+v", r)
		}
	})

	t.Run("page_from mayor que page_to no contiene ninguna página", func(t *testing.T) {
		// Learning rejects this shape with a 400; if it ever reaches the worker it is
		// a range without text, never a panic and never the whole document.
		res, err := extractRange(t, data, PageRange{From: 3, To: 2})
		assert.ErrorIs(t, err, ErrPageRangeWithoutText)
		assert.Nil(t, res)
	})

	t.Run("los umbrales miran solo las páginas del rango", func(t *testing.T) {
		// Without a range, two empty pages out of three lower the average words per
		// page (60/3 = 20 still passes); with the range 3..3 the average is 60.
		res, err := extractRange(t, data, PageRange{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, pageNumbers(res.Pages))

		sparse := buildTestPDF(t, []string{textPage("beta", 60), "", "", "", "", "", "", ""})
		_, err = extractRange(t, sparse, PageRange{})
		assert.ErrorIs(t, err, ErrPDFScanned, "una de ocho páginas con texto es «escaneado» en el documento entero")
		res, err = extractRange(t, sparse, PageRange{To: 1})
		require.NoError(t, err, "la misma página, sola en el rango, sí tiene texto")
		assert.Equal(t, []int{1}, pageNumbers(res.Pages))
	})
}

func TestPageRange_EmptyPageKeepsNumbering(t *testing.T) {
	data := buildTestPDF(t, []string{textPage("uno", 60), "", textPage("tres", 60)})

	res, err := extractRange(t, data, PageRange{})
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3}, pageNumbers(res.Pages))
	assert.Empty(t, res.Pages[1].Text)
	assert.Equal(t, "uno0", strings.Fields(res.Pages[0].Text)[0])
	assert.Equal(t, "tres0", strings.Fields(res.Pages[2].Text)[0])
	assert.Equal(t, strings.Fields(res.Text), pageWords(res.Pages))

	res, err = extractRange(t, data, PageRange{From: 2})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 3}, pageNumbers(res.Pages))
}

func TestPageRange_IsSet(t *testing.T) {
	assert.False(t, PageRange{}.IsSet())
	assert.True(t, PageRange{From: 1}.IsSet())
	assert.True(t, PageRange{To: 3}.IsSet())
	assert.True(t, PageRange{From: 2, To: 3}.IsSet())
}

func TestPageRange_SentinelsAreData(t *testing.T) {
	tr := NewTranslator()
	for _, err := range []error{
		ErrPageRangeOutOfDocument,
		fmt.Errorf("%w: página 7 de 6", ErrPageRangeOutOfDocument),
		ErrPageRangeWithoutText,
	} {
		assert.Equal(t, flow.CauseData, tr.Cause(context.Background(), err), "%v", err)
	}
}
