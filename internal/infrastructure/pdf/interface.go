package pdf

import (
	"context"
	"io"
)

// Extractor define la interfaz para extractores de texto desde PDF
type Extractor interface {
	// ExtractWithMetadata extracts the PDF's text and metadata. pageRange bounds the
	// pages that are read; its zero value (PageRange{}) is the whole document.
	ExtractWithMetadata(ctx context.Context, reader io.Reader, pageRange PageRange) (*ExtractionResult, error)
}

// Page is one page of the extracted range: its PDF index (1-based, also when an
// earlier page could not be read) and its cleaned text ("" if it could not be read).
type Page struct {
	Number int
	Text   string
}

// PageRange bounds the pages to extract, both ends inclusive and 1-based. A zero
// (or negative) end means that end is open: PageRange{} is the whole document.
type PageRange struct {
	From int
	To   int
}

// IsSet reports whether the range bounds at least one end.
func (r PageRange) IsSet() bool {
	return r.From > 0 || r.To > 0
}

// ExtractionResult contiene el resultado de la extracción
type ExtractionResult struct {
	Text      string            // Cleaned extracted text (of the range's pages)
	RawText   string            // Texto sin procesar
	PageCount int               // Pages of the whole document
	WordCount int               // Número de palabras
	Metadata  map[string]string // Metadatos del PDF (autor, título, etc.)
	HasImages bool              // Si el PDF contiene imágenes
	IsScanned bool              // Si es un PDF escaneado (sin texto)
	// Pages holds the pages of the range in order, each with its own cleaned text.
	// Their words, in order, are exactly the words of Text.
	Pages []Page
}

// Cleaner define la interfaz para limpiadores de texto
type Cleaner interface {
	// Clean limpia y normaliza texto extraído de PDF
	Clean(text string) string

	// RemoveHeaders elimina encabezados y pies de página
	RemoveHeaders(text string) string

	// NormalizeSpaces normaliza espacios en blanco
	NormalizeSpaces(text string) string
}
